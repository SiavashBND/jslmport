package idempotency

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/siavashbnd/jslmport/shared/go/apperr"
	"github.com/siavashbnd/jslmport/shared/go/httpx"
)

// Options configures Middleware.
type Options struct {
	// Scope returns the namespace for keys, e.g. the authenticated user id or
	// the calling service. Required.
	Scope func(r *http.Request) string
	// Optional lets requests without the header through unprotected.
	// By default (false) a missing header is rejected with 400.
	Optional bool
	TTL      time.Duration
	Logger   *slog.Logger
}

// Middleware enforces the Idempotency-Key contract on the wrapped handler.
func Middleware(store Store, o Options) func(http.Handler) http.Handler {
	if o.TTL == 0 {
		o.TTL = DefaultTTL
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			key := r.Header.Get(Header)
			if key == "" {
				if o.Optional {
					next.ServeHTTP(w, r)
					return
				}
				apperr.Write(w, r, apperr.Validation("Idempotency-Key header is required", nil))
				return
			}
			if !ValidKey(key) {
				apperr.Write(w, r, apperr.Validation("invalid Idempotency-Key", nil))
				return
			}
			body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, httpx.MaxBodyBytes))
			if err != nil {
				apperr.Write(w, r, apperr.Validation("cannot read request body", nil))
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))

			scope := o.Scope(r)
			hash := Hash(r.Method, r.URL.Path, body)
			ctx := r.Context()

			existing, err := store.Reserve(ctx, scope, key, hash, o.TTL)
			if err != nil {
				apperr.Write(w, r, apperr.Internal(err))
				return
			}
			if existing != nil {
				switch {
				case existing.RequestHash != hash:
					apperr.Write(w, r, apperr.New(http.StatusConflict, apperr.CodeIdempotencyMismatch,
						"Idempotency-Key was already used with a different request"))
				case !existing.Completed:
					apperr.Write(w, r, apperr.New(http.StatusConflict, apperr.CodeIdempotencyInProgress,
						"a request with this Idempotency-Key is still being processed"))
				default:
					if existing.ContentType != "" {
						w.Header().Set("Content-Type", existing.ContentType)
					}
					w.Header().Set(ReplayedHeader, "true")
					w.WriteHeader(existing.StatusCode)
					_, _ = w.Write(existing.Body) //nolint:gosec // replays our own stored response verbatim
				}
				return
			}

			rec := &captureWriter{ResponseWriter: w}
			completed := false
			defer func() {
				// Release on panic or 5xx so the client can safely retry.
				if !completed {
					if err := store.Release(ctx, scope, key); err != nil {
						o.Logger.ErrorContext(ctx, "idempotency release failed", "error", err)
					}
				}
			}()
			next.ServeHTTP(rec, r)
			if rec.status == 0 {
				rec.status = http.StatusOK
			}
			if rec.status >= 500 {
				return
			}
			if err := store.Complete(ctx, scope, key, rec.status, rec.Header().Get("Content-Type"), rec.buf.Bytes(), o.TTL); err != nil {
				o.Logger.ErrorContext(ctx, "idempotency complete failed", "error", err)
				return
			}
			completed = true
		})
	}
}

type captureWriter struct {
	http.ResponseWriter
	status int
	buf    bytes.Buffer
}

func (c *captureWriter) WriteHeader(code int) {
	if c.status == 0 {
		c.status = code
	}
	c.ResponseWriter.WriteHeader(code)
}

func (c *captureWriter) Write(b []byte) (int, error) {
	if c.status == 0 {
		c.status = http.StatusOK
	}
	c.buf.Write(b)
	return c.ResponseWriter.Write(b)
}
