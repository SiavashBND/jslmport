// Package logger builds the platform's structured JSON logger on top of slog.
//
// Every record carries the fixed fields:
//
//	ts, level, service, request_id, trace_id, correlation_id, user_id?, order_id?, msg
//
// Sensitive attributes (phone numbers, tokens, API keys, card numbers) are
// masked automatically by attribute name — see package mask.
package logger

import (
	"context"
	"io"
	"log/slog"
	"os"
	"strings"

	"go.opentelemetry.io/otel/trace"

	"github.com/siavashbnd/jslmport/shared/go/mask"
	"github.com/siavashbnd/jslmport/shared/go/reqctx"
)

// New returns a JSON logger for service writing to w (os.Stdout when nil).
func New(service, level string, w io.Writer) *slog.Logger {
	if w == nil {
		w = os.Stdout
	}
	h := slog.NewJSONHandler(w, &slog.HandlerOptions{
		Level:       ParseLevel(level),
		ReplaceAttr: replaceAttr,
	})
	return slog.New(&contextHandler{Handler: h}).With(slog.String("service", service))
}

// ParseLevel maps "debug|info|warn|error" to slog levels (default info).
func ParseLevel(s string) slog.Level {
	switch strings.ToLower(s) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

func replaceAttr(groups []string, a slog.Attr) slog.Attr {
	if len(groups) == 0 {
		switch a.Key {
		case slog.TimeKey:
			a.Key = "ts"
			a.Value = slog.StringValue(a.Value.Time().UTC().Format("2006-01-02T15:04:05.000Z07:00"))
			return a
		case slog.LevelKey:
			a.Value = slog.StringValue(strings.ToLower(a.Value.String()))
			return a
		}
	}
	if a.Value.Kind() == slog.KindString {
		if v := mask.Value(a.Key, a.Value.String()); v != a.Value.String() {
			a.Value = slog.StringValue(v)
		}
	} else if a.Value.Kind() != slog.KindGroup && mask.IsSensitive(a.Key) {
		a.Value = slog.StringValue("[REDACTED]")
	}
	return a
}

// contextHandler enriches each record with identifiers found in the context.
type contextHandler struct{ slog.Handler }

func (h *contextHandler) Handle(ctx context.Context, r slog.Record) error {
	if ctx != nil {
		if v := reqctx.RequestID(ctx); v != "" {
			r.AddAttrs(slog.String("request_id", v))
		}
		if v := reqctx.CorrelationID(ctx); v != "" {
			r.AddAttrs(slog.String("correlation_id", v))
		}
		if sc := trace.SpanContextFromContext(ctx); sc.IsValid() {
			r.AddAttrs(slog.String("trace_id", sc.TraceID().String()), slog.String("span_id", sc.SpanID().String()))
		}
		if v := reqctx.UserID(ctx); v != "" {
			r.AddAttrs(slog.String("user_id", v))
		}
		if v := reqctx.OrderID(ctx); v != "" {
			r.AddAttrs(slog.String("order_id", v))
		}
	}
	return h.Handler.Handle(ctx, r)
}

func (h *contextHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &contextHandler{h.Handler.WithAttrs(attrs)}
}

func (h *contextHandler) WithGroup(name string) slog.Handler {
	return &contextHandler{h.Handler.WithGroup(name)}
}
