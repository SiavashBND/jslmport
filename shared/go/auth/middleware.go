package auth

import (
	"context"
	"net/http"
	"strings"

	"github.com/siavashbnd/jslmport/shared/go/apperr"
	"github.com/siavashbnd/jslmport/shared/go/reqctx"
)

// RevocationCheck optionally rejects tokens whose session was revoked.
type RevocationCheck func(ctx context.Context, c *Claims) (revoked bool, err error)

// Middleware requires a valid bearer token. Allowed lists the accepted token
// types (default: access tokens only).
func Middleware(v *Verifier, revoked RevocationCheck, allowed ...string) func(http.Handler) http.Handler {
	if len(allowed) == 0 {
		allowed = []string{TypeAccess}
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, ok := bearer(r)
			if !ok {
				apperr.Write(w, r, apperr.Unauthorized("missing bearer token"))
				return
			}
			c, err := v.Verify(r.Context(), raw)
			if err != nil {
				apperr.Write(w, r, apperr.Unauthorized("invalid or expired token"))
				return
			}
			typeOK := false
			for _, t := range allowed {
				typeOK = typeOK || c.Type == t
			}
			if !typeOK {
				apperr.Write(w, r, apperr.Unauthorized("token type not accepted here"))
				return
			}
			if revoked != nil {
				isRevoked, err := revoked(r.Context(), c)
				if err != nil {
					apperr.Write(w, r, apperr.Unavailable("cannot check token revocation"))
					return
				}
				if isRevoked {
					apperr.Write(w, r, apperr.Unauthorized("session revoked"))
					return
				}
			}
			ctx := WithClaims(r.Context(), c)
			if c.Type == TypeAccess {
				ctx = reqctx.WithUserID(ctx, c.Subject)
			}
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// RequireScope allows only service tokens carrying at least one of scopes.
func RequireScope(scopes ...string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c := ClaimsFrom(r.Context())
			ok := false
			for _, s := range scopes {
				ok = ok || (c != nil && c.Type == TypeService && c.HasScope(s))
			}
			if !ok {
				apperr.Write(w, r, apperr.Forbidden("requires a service token with scope "+strings.Join(scopes, " or ")))
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

func bearer(r *http.Request) (string, bool) {
	h := r.Header.Get("Authorization")
	const p = "Bearer "
	if len(h) <= len(p) || !strings.EqualFold(h[:len(p)], p) {
		return "", false
	}
	return strings.TrimSpace(h[len(p):]), true
}
