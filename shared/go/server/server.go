// Package server wires the standard router (middleware chain, health and
// metrics endpoints) and runs an http.Server with graceful shutdown.
package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"github.com/siavashbnd/jslmport/shared/go/health"
	"github.com/siavashbnd/jslmport/shared/go/httpx/middleware"
)

// NewRouter returns a chi router with the standard middleware chain and the
// /healthz, /readyz and /metrics endpoints mounted.
func NewRouter(log *slog.Logger, checks map[string]health.Checker) chi.Router {
	r := chi.NewRouter()
	r.Use(middleware.RequestID, middleware.Recoverer(log), middleware.Observe(log))
	r.Get("/healthz", health.Liveness)
	r.Get("/readyz", health.Readiness(checks))
	r.Handle("/metrics", promhttp.Handler())
	return r
}

// New builds an http.Server whose handler is traced with otelhttp (extracts
// the incoming traceparent and starts the server span).
func New(addr string, h http.Handler) *http.Server {
	return &http.Server{
		Addr: addr,
		Handler: otelhttp.NewHandler(h, "http.server", otelhttp.WithFilter(func(r *http.Request) bool {
			return r.URL.Path != "/healthz" && r.URL.Path != "/readyz" && r.URL.Path != "/metrics"
		})),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       90 * time.Second,
	}
}

// Run serves until ctx is cancelled, then shuts down gracefully (15s budget).
func Run(ctx context.Context, log *slog.Logger, srv *http.Server) error {
	errCh := make(chan error, 1)
	go func() {
		log.Info("http server listening", "addr", srv.Addr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()
	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
	}
	log.Info("shutting down http server")
	sctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return srv.Shutdown(sctx)
}

// Probe is the container healthcheck (`server healthcheck`): it GETs
// http://127.0.0.1<port>/readyz, where port comes from addr (e.g. ":8101").
// Distroless images have no curl, so the service binary probes itself.
func Probe(addr string) error {
	port := addr
	if i := strings.LastIndex(addr, ":"); i >= 0 {
		port = addr[i:]
	}
	c := &http.Client{Timeout: 3 * time.Second}
	resp, err := c.Get("http://127.0.0.1" + port + "/readyz") //nolint:noctx // short-lived CLI probe
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("readyz returned %d", resp.StatusCode)
	}
	return nil
}
