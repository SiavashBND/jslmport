// Command server runs provider-engine.
//
//	server                 serve HTTP, dispatcher, poller, health checks and nightly reconciliation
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
	"time"

	"github.com/siavashbnd/jslmport/services/provider-engine/internal/adapters/clients"
	httpadapter "github.com/siavashbnd/jslmport/services/provider-engine/internal/adapters/http"
	"github.com/siavashbnd/jslmport/services/provider-engine/internal/adapters/postgres"
	"github.com/siavashbnd/jslmport/services/provider-engine/internal/adapters/provider/mockprovider"
	"github.com/siavashbnd/jslmport/services/provider-engine/internal/app"
	"github.com/siavashbnd/jslmport/services/provider-engine/internal/config"
	"github.com/siavashbnd/jslmport/services/provider-engine/migrations"
	"github.com/siavashbnd/jslmport/shared/go/auth"
	"github.com/siavashbnd/jslmport/shared/go/env"
	"github.com/siavashbnd/jslmport/shared/go/health"
	"github.com/siavashbnd/jslmport/shared/go/httpclient"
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
		if err := server.Probe(env.String("HTTP_ADDR", ":8106")); err != nil {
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

	router := server.NewRouter(log, map[string]health.Checker{"postgres": pool.Ping, "rabbitmq": mq.Ping})

	// Manual dependency injection. Each supplier is an adapter behind
	// app.Provider; the first real supplier joins here in M1.11.
	providers := map[string]app.Provider{}
	if cfg.MockProviderEnabled {
		key := cfg.MockProviderSecret
		if key == "" {
			b := make([]byte, 32)
			_, _ = rand.Read(b)
			key = hex.EncodeToString(b)
			log.Warn("MOCK_PROVIDER_SECRET not set: using a random one")
		}
		for _, code := range []string{"mock", "mock2"} {
			providers[code] = &mockprovider.Provider{DB: pool, ProviderCode: code, Secret: []byte(key)}
		}
		log.Warn("mock suppliers enabled: no real top-up happens")
	}
	if len(providers) == 0 {
		return fmt.Errorf("no supplier is configured")
	}

	peerHTTP := httpclient.New(httpclient.Options{Timeout: 3 * time.Second})
	tokens := &auth.ClientCredentials{
		URL: cfg.IdentityURL + "/internal/v1/auth/token", ClientID: cfg.ClientID, ClientSecret: secret,
		Scopes: []string{"catalog:read"}, HTTP: peerHTTP,
	}
	repo := postgres.New(pool)
	repo.FirstPollAfter = cfg.FirstPollAfter
	svc := &app.Service{
		Repo:              repo,
		Catalog:           &clients.Catalog{BaseURL: cfg.CatalogURL, HTTP: peerHTTP, Tokens: tokens},
		Providers:         providers,
		CallbackAllowlist: cfg.CallbackAllowlist,
		Config: app.Config{
			CallTimeout: cfg.CallTimeout, FirstPollAfter: cfg.FirstPollAfter, EscalateAfter: cfg.EscalateAfter,
			RatePerSecond: cfg.RatePerSecond, Burst: cfg.Burst,
			BreakerFailures: uint32(cfg.BreakerFailures), BreakerOpenFor: cfg.BreakerOpenFor, //nolint:gosec // validated >= 1
		},
		Log: log,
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
	go svc.RunHealth(ctx, cfg.HealthInterval)
	go svc.RunWorkers(ctx, cfg.WorkerInterval)
	go svc.RunNightly(ctx, cfg.ReconcileHourUTC)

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
