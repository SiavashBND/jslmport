// Command server runs the hello service — the Phase 0 walking skeleton that
// proves the gateway, logging, metrics and tracing pipeline end to end.
package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/siavashbnd/jslmport/services/hello-service/internal/adapters/http"
	"github.com/siavashbnd/jslmport/services/hello-service/internal/app"
	"github.com/siavashbnd/jslmport/services/hello-service/internal/config"
	"github.com/siavashbnd/jslmport/shared/go/env"
	"github.com/siavashbnd/jslmport/shared/go/logger"
	"github.com/siavashbnd/jslmport/shared/go/otelx"
	"github.com/siavashbnd/jslmport/shared/go/server"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		if err := server.Probe(env.String("HTTP_ADDR", ":8100")); err != nil {
			os.Exit(1)
		}
		return
	}
	if err := run(); err != nil {
		slog.Error("fatal", "error", err)
		os.Exit(1)
	}
}

func run() error {
	cfg := config.Load()
	log := logger.New(cfg.ServiceName, cfg.LogLevel, os.Stdout)
	slog.SetDefault(log)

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

	// Manual dependency injection.
	svc := &app.Service{Log: log}
	router := server.NewRouter(log, nil) // no external dependencies to check yet
	(&http.Handler{Svc: svc}).Routes(router)

	return server.Run(ctx, log, server.New(cfg.HTTPAddr, router))
}
