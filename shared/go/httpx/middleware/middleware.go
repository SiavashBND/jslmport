// Package middleware provides the standard HTTP middleware chain:
// request-id/correlation-id, panic recovery, access logging, Prometheus
// metrics and span naming. Tracing itself is done by otelhttp in server.
package middleware

import (
	"errors"
	"log/slog"
	"net/http"
	"runtime/debug"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/siavashbnd/jslmport/shared/go/apperr"
	"github.com/siavashbnd/jslmport/shared/go/reqctx"
)

// RequestID reads X-Request-ID / X-Correlation-ID (generating them when
// missing or malformed), stores them in the context and echoes them back.
func RequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rid := sanitizeID(r.Header.Get(reqctx.HeaderRequestID))
		if rid == "" {
			rid = uuid.NewString()
		}
		cid := sanitizeID(r.Header.Get(reqctx.HeaderCorrelationID))
		if cid == "" {
			cid = rid
		}
		ctx := reqctx.WithCorrelationID(reqctx.WithRequestID(r.Context(), rid), cid)
		w.Header().Set(reqctx.HeaderRequestID, rid)
		w.Header().Set(reqctx.HeaderCorrelationID, cid)
		if span := trace.SpanFromContext(ctx); span.IsRecording() {
			span.SetAttributes(attribute.String("request_id", rid), attribute.String("correlation_id", cid))
		}
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// sanitizeID accepts only short printable IDs to avoid log/header injection.
func sanitizeID(s string) string {
	if len(s) == 0 || len(s) > 128 {
		return ""
	}
	for _, c := range s {
		ok := c == '-' || c == '_' || c == '.' || c == ':' ||
			(c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		if !ok {
			return ""
		}
	}
	return s
}

// Recoverer turns panics into a 500 INTERNAL_ERROR response.
func Recoverer(log *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer func() {
				if rec := recover(); rec != nil {
					if err, ok := rec.(error); ok && errors.Is(err, http.ErrAbortHandler) {
						panic(rec)
					}
					log.ErrorContext(r.Context(), "panic recovered", "panic", rec, "stack", string(debug.Stack()))
					apperr.Write(w, r, apperr.New(http.StatusInternalServerError, apperr.CodeInternal, "internal error"))
				}
			}()
			next.ServeHTTP(w, r)
		})
	}
}

// StatusRecorder captures the status code and bytes written.
type StatusRecorder struct {
	http.ResponseWriter
	Status int
	Bytes  int
}

func (s *StatusRecorder) WriteHeader(code int) {
	if s.Status == 0 {
		s.Status = code
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *StatusRecorder) Write(b []byte) (int, error) {
	if s.Status == 0 {
		s.Status = http.StatusOK
	}
	n, err := s.ResponseWriter.Write(b)
	s.Bytes += n
	return n, err
}

func (s *StatusRecorder) Unwrap() http.ResponseWriter { return s.ResponseWriter }

var (
	httpDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "http_request_duration_seconds",
		Help:    "HTTP request latency.",
		Buckets: []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10},
	}, []string{"method", "route", "code"})
	httpTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "http_requests_total",
		Help: "HTTP requests by status code.",
	}, []string{"method", "route", "code"})
)

// Observe logs each request, records Prometheus metrics and renames the
// current span to "<METHOD> <route pattern>" once routing is known.
// Probe endpoints (/healthz, /readyz, /metrics) are not logged.
func Observe(log *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			rec := &StatusRecorder{ResponseWriter: w}
			next.ServeHTTP(rec, r)
			if rec.Status == 0 {
				rec.Status = http.StatusOK
			}
			route := routePattern(r)
			code := strconv.Itoa(rec.Status)
			dur := time.Since(start)
			httpDuration.WithLabelValues(r.Method, route, code).Observe(dur.Seconds())
			httpTotal.WithLabelValues(r.Method, route, code).Inc()

			span := trace.SpanFromContext(r.Context())
			span.SetName(r.Method + " " + route)
			span.SetAttributes(attribute.String("http.route", route))

			if route == "/healthz" || route == "/readyz" || route == "/metrics" {
				return
			}
			lvl := slog.LevelInfo
			if rec.Status >= 500 {
				lvl = slog.LevelError
			} else if rec.Status >= 400 {
				lvl = slog.LevelWarn
			}
			log.Log(r.Context(), lvl, "http request",
				"method", r.Method, "route", route, "path", r.URL.Path,
				"status", rec.Status, "duration_ms", dur.Milliseconds(), "bytes", rec.Bytes,
				"remote_ip", r.RemoteAddr, "user_agent", r.UserAgent())
		})
	}
}

func routePattern(r *http.Request) string {
	if rc := chi.RouteContext(r.Context()); rc != nil {
		if p := rc.RoutePattern(); p != "" {
			return p
		}
	}
	return "unmatched"
}
