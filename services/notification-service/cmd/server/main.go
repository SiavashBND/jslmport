// Command server runs notification-service.
//
//	server                 serve HTTP
//	server migrate up      apply migrations
//	server migrate down N  roll back N migrations
//	server migrate version
package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/siavashbnd/jslmport/services/notification-service/internal/adapters/clients"
	eventsadapter "github.com/siavashbnd/jslmport/services/notification-service/internal/adapters/events"
	httpadapter "github.com/siavashbnd/jslmport/services/notification-service/internal/adapters/http"
	"github.com/siavashbnd/jslmport/services/notification-service/internal/adapters/postgres"
	"github.com/siavashbnd/jslmport/services/notification-service/internal/adapters/sms"
	"github.com/siavashbnd/jslmport/services/notification-service/internal/app"
	"github.com/siavashbnd/jslmport/services/notification-service/internal/config"
	"github.com/siavashbnd/jslmport/services/notification-service/internal/templates"
	"github.com/siavashbnd/jslmport/services/notification-service/migrations"
	"github.com/siavashbnd/jslmport/shared/go/auth"
	"github.com/siavashbnd/jslmport/shared/go/env"
	"github.com/siavashbnd/jslmport/shared/go/health"
	"github.com/siavashbnd/jslmport/shared/go/httpclient"
	"github.com/siavashbnd/jslmport/shared/go/logger"
	"github.com/siavashbnd/jslmport/shared/go/migrator"
	"github.com/siavashbnd/jslmport/shared/go/otelx"
	"github.com/siavashbnd/jslmport/shared/go/pgxutil"
	"github.com/siavashbnd/jslmport/shared/go/rabbitmq"
	"github.com/siavashbnd/jslmport/shared/go/server"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		if err := server.Probe(env.String("HTTP_ADDR", ":8107")); err != nil {
			os.Exit(1)
		}
		return
	}
	if err := run(os.Args[1:]); err != nil {
		slog.Error("fatal", "error", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	log := logger.New(cfg.ServiceName, cfg.LogLevel, os.Stdout)
	slog.SetDefault(log)

	if len(args) > 0 && args[0] == "migrate" {
		return migrate(cfg, args[1:])
	}
	if cfg.MigrateOnStart {
		if err := migrator.Up(migrations.FS, cfg.DatabaseURL); err != nil {
			return err
		}
		log.Info("migrations applied")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	shutdownTracing, err := otelx.Setup(ctx, otelx.Config{
		ServiceName: cfg.ServiceName, ServiceVersion: cfg.Version, Environment: cfg.Environment,
		Endpoint: cfg.OTLPEndpoint, SampleRatio: cfg.SampleRatio,
	})
	if err != nil {
		return err
	}
	defer func() { _ = shutdownTracing(context.Background()) }()

	pool, err := pgxutil.Connect(ctx, cfg.DatabaseURL)
	if err != nil {
		return fmt.Errorf("postgres: %w", err)
	}
	defer pool.Close()

	mq := rabbitmq.NewConn(cfg.RabbitURL)
	defer mq.Close()

	secret, err := cfg.ClientSecret()
	if err != nil {
		return fmt.Errorf("service client secret: %w", err)
	}

	tpls, err := templates.Load(cfg.MessagesFile)
	if err != nil {
		return err
	}
	if err := tpls.CheckLanguages(cfg.SMSLanguages); err != nil {
		return err
	}

	// Manual dependency injection.
	peerHTTP := httpclient.New(httpclient.Options{Timeout: 3 * time.Second})
	tokens := &auth.ClientCredentials{
		URL: cfg.IdentityURL + "/internal/v1/auth/token", ClientID: cfg.ClientID, ClientSecret: secret,
		Scopes: []string{"orders:read", "users:contact"}, HTTP: peerHTTP,
	}
	mock := sms.NewMock() // the only provider until M1.11 (config refuses it in prod)
	svc := &app.Service{
		Repo:             postgres.New(pool),
		Orders:           &clients.Orders{BaseURL: cfg.OrderURL, HTTP: peerHTTP, Tokens: tokens},
		Contacts:         &clients.Identity{BaseURL: cfg.IdentityURL, HTTP: peerHTTP, Tokens: tokens},
		Sender:           mock,
		Templates:        tpls,
		Log:              log,
		SupportPhone:     cfg.SupportPhone,
		SMSLanguages:     cfg.SMSLanguages,
		UnderReviewDelay: cfg.UnderReviewDelay,
		MaxAttempts:      cfg.MaxAttempts,
		MaxAge:           cfg.MaxAge,
	}
	handler := &httpadapter.Handler{
		Svc: svc,
		Verifier: &auth.Verifier{
			Keys:   &auth.RemoteKeySet{URL: cfg.JWKSURL},
			Issuer: cfg.JWTIssuer, Audience: cfg.JWTAudience,
		},
		DevInbox: mock,
	}
	log.Warn("SMS provider is the mock: messages go to the dev inbox at /internal/v1/dev/sms")

	go svc.RunSender(ctx, cfg.SendInterval)
	consumer := &rabbitmq.Consumer{Conn: mq, DB: pool, Queue: eventsadapter.Queue, Handler: eventsadapter.Handler(svc), Logger: log}
	go func() {
		if err := consumer.Run(ctx); err != nil && ctx.Err() == nil {
			log.Error("event consumer stopped", "error", err)
			stop()
		}
	}()
	log.Info("notifications configured", "under_review_delay", cfg.UnderReviewDelay, "max_attempts", cfg.MaxAttempts)

	router := server.NewRouter(log, map[string]health.Checker{"postgres": pool.Ping, "rabbitmq": mq.Ping})
	handler.Routes(router)
	return server.Run(ctx, log, server.New(cfg.HTTPAddr, router))
}

func migrate(cfg config.Config, args []string) error {
	cmd := "up"
	if len(args) > 0 {
		cmd = args[0]
	}
	switch cmd {
	case "up":
		if err := migrator.Up(migrations.FS, cfg.DatabaseURL); err != nil {
			return err
		}
	case "down":
		n := 1
		if len(args) > 1 {
			if v, err := strconv.Atoi(args[1]); err == nil {
				n = v
			}
		}
		if err := migrator.Down(migrations.FS, cfg.DatabaseURL, n); err != nil {
			return err
		}
	case "version":
	default:
		return fmt.Errorf("unknown migrate command %q (up|down N|version)", cmd)
	}
	v, dirty, err := migrator.Version(migrations.FS, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	slog.Info("migration status", "version", v, "dirty", dirty)
	return nil
}
