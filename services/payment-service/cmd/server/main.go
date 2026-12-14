// Command server runs payment-service.
//
//	server                 serve HTTP
//	server migrate up      apply migrations
//	server migrate down N  roll back N migrations
//	server migrate version
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"syscall"

	eventsadapter "github.com/siavashbnd/jslmport/services/payment-service/internal/adapters/events"
	"github.com/siavashbnd/jslmport/services/payment-service/internal/adapters/gateway/mockgateway"
	httpadapter "github.com/siavashbnd/jslmport/services/payment-service/internal/adapters/http"
	"github.com/siavashbnd/jslmport/services/payment-service/internal/adapters/postgres"
	"github.com/siavashbnd/jslmport/services/payment-service/internal/app"
	"github.com/siavashbnd/jslmport/services/payment-service/internal/config"
	"github.com/siavashbnd/jslmport/services/payment-service/migrations"
	"github.com/siavashbnd/jslmport/shared/go/auth"
	"github.com/siavashbnd/jslmport/shared/go/env"
	"github.com/siavashbnd/jslmport/shared/go/health"
	"github.com/siavashbnd/jslmport/shared/go/idempotency"
	"github.com/siavashbnd/jslmport/shared/go/logger"
	"github.com/siavashbnd/jslmport/shared/go/migrator"
	"github.com/siavashbnd/jslmport/shared/go/otelx"
	"github.com/siavashbnd/jslmport/shared/go/outbox"
	"github.com/siavashbnd/jslmport/shared/go/pgxutil"
	"github.com/siavashbnd/jslmport/shared/go/rabbitmq"
	"github.com/siavashbnd/jslmport/shared/go/server"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		if err := server.Probe(env.String("HTTP_ADDR", ":8105")); err != nil {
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

	router := server.NewRouter(log, map[string]health.Checker{"postgres": pool.Ping, "rabbitmq": mq.Ping})

	// Manual dependency injection. Each gateway is an adapter behind
	// app.Gateway; the licensed real gateway joins here in M1.11.
	gateways := map[string]app.Gateway{}
	if cfg.MockGatewayEnabled {
		secret := cfg.MockGatewaySecret
		if secret == "" {
			b := make([]byte, 32)
			_, _ = rand.Read(b)
			secret = hex.EncodeToString(b)
			log.Warn("MOCK_GATEWAY_SECRET not set: using a random one (callbacks from before a restart will fail their signature)")
		}
		mock := &mockgateway.Gateway{DB: pool, PageURL: cfg.MockGatewayPageURL, Secret: []byte(secret)}
		gateways[mock.Code()] = mock
		(&mockgateway.Pages{G: mock, Log: log}).Routes(router, "/api/v1/payments/mock-gateway")
		log.Warn("mock payment gateway enabled: no real money moves")
	}
	if _, ok := gateways[cfg.DefaultGateway]; !ok {
		return fmt.Errorf("DEFAULT_GATEWAY %q is not configured", cfg.DefaultGateway)
	}
	svc := &app.Service{
		Repo: postgres.New(pool), Gateways: gateways, DefaultGateway: cfg.DefaultGateway,
		CallbackBaseURL: cfg.CallbackBaseURL, CallbackAllowlist: cfg.CallbackAllowlist,
		TTL: cfg.TTL, VerifyAfter: cfg.VerifyAfter, Log: log,
	}
	handler := &httpadapter.Handler{
		Svc: svc,
		Verifier: &auth.Verifier{
			Keys:   &auth.RemoteKeySet{URL: cfg.JWKSURL},
			Issuer: cfg.JWTIssuer, Audience: cfg.JWTAudience,
		},
		Idempotency: idempotency.PostgresStore{DB: pool},
	}

	relay := &outbox.Relay{DB: pool, Publisher: &rabbitmq.Publisher{Conn: mq}, Logger: log}
	go relay.Run(ctx)
	go svc.RunVerifier(ctx, cfg.VerifyInterval)
	go svc.RunRefunds(ctx, cfg.RefundInterval)
	go svc.RunNightly(ctx, cfg.ReconcileHourUTC)
	consumer := &rabbitmq.Consumer{Conn: mq, DB: pool, Queue: eventsadapter.Queue, Handler: eventsadapter.Handler(svc), Logger: log}
	go func() { _ = consumer.Run(ctx) }()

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
