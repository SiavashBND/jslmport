// Package reqctx carries request-scoped identifiers through context.Context
// so that logs, outgoing HTTP calls and published events can propagate them.
package reqctx

import "context"

type key int

const (
	requestIDKey key = iota
	correlationIDKey
	userIDKey
	orderIDKey
)

// Header names used across the platform.
const (
	HeaderRequestID     = "X-Request-ID"
	HeaderCorrelationID = "X-Correlation-ID"
)

func with(ctx context.Context, k key, v string) context.Context {
	if v == "" {
		return ctx
	}
	return context.WithValue(ctx, k, v)
}

func get(ctx context.Context, k key) string {
	if ctx == nil {
		return ""
	}
	v, _ := ctx.Value(k).(string)
	return v
}

func WithRequestID(ctx context.Context, id string) context.Context {
	return with(ctx, requestIDKey, id)
}
func RequestID(ctx context.Context) string { return get(ctx, requestIDKey) }

func WithCorrelationID(ctx context.Context, id string) context.Context {
	return with(ctx, correlationIDKey, id)
}
func CorrelationID(ctx context.Context) string { return get(ctx, correlationIDKey) }

func WithUserID(ctx context.Context, id string) context.Context { return with(ctx, userIDKey, id) }
func UserID(ctx context.Context) string                         { return get(ctx, userIDKey) }

func WithOrderID(ctx context.Context, id string) context.Context { return with(ctx, orderIDKey, id) }
func OrderID(ctx context.Context) string                         { return get(ctx, orderIDKey) }
