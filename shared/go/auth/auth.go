// Package auth verifies access tokens (JWT, RS256) issued by identity-service
// and exposes the authenticated principal through the request context.
//
// Services fetch identity's public keys from /.well-known/jwks.json (cached,
// refreshed on unknown kid). Only RS256 is accepted.
package auth

import (
	"context"
	"crypto/rsa"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// Token types carried in the "typ" claim.
const (
	TypeAccess  = "access"
	TypeService = "service"
)

// Claims are the platform's JWT claims.
type Claims struct {
	jwt.RegisteredClaims
	Type      string   `json:"typ"`
	SessionID string   `json:"sid,omitempty"`
	Roles     []string `json:"roles,omitempty"`
	Scope     []string `json:"scope,omitempty"`
}

// UserID returns the subject.
func (c *Claims) UserID() string { return c.Subject }

// HasRole reports whether the principal has role r.
func (c *Claims) HasRole(r string) bool { return slices.Contains(c.Roles, r) }

// HasScope reports whether a service token carries scope s.
func (c *Claims) HasScope(s string) bool { return slices.Contains(c.Scope, s) }

// KeySet resolves a verification key by key id.
type KeySet interface {
	Key(ctx context.Context, kid string) (*rsa.PublicKey, error)
}

// ErrUnknownKey is returned when no key matches the token's kid.
var ErrUnknownKey = errors.New("auth: unknown signing key")

// StaticKeySet is a fixed kid -> key map (used by identity-service itself and tests).
type StaticKeySet map[string]*rsa.PublicKey

func (s StaticKeySet) Key(_ context.Context, kid string) (*rsa.PublicKey, error) {
	if k, ok := s[kid]; ok {
		return k, nil
	}
	return nil, ErrUnknownKey
}

// Verifier validates tokens.
type Verifier struct {
	Keys     KeySet
	Issuer   string
	Audience string
	Leeway   time.Duration // default 30s
}

// Verify parses and validates raw, returning its claims.
func (v *Verifier) Verify(ctx context.Context, raw string) (*Claims, error) {
	leeway := v.Leeway
	if leeway == 0 {
		leeway = 30 * time.Second
	}
	claims := &Claims{}
	_, err := jwt.ParseWithClaims(raw, claims, func(t *jwt.Token) (any, error) {
		kid, _ := t.Header["kid"].(string)
		if kid == "" {
			return nil, errors.New("auth: missing kid")
		}
		return v.Keys.Key(ctx, kid)
	},
		jwt.WithValidMethods([]string{jwt.SigningMethodRS256.Alg()}),
		jwt.WithIssuer(v.Issuer),
		jwt.WithAudience(v.Audience),
		jwt.WithExpirationRequired(),
		jwt.WithIssuedAt(),
		jwt.WithLeeway(leeway),
	)
	if err != nil {
		return nil, fmt.Errorf("auth: invalid token: %w", err)
	}
	if claims.Subject == "" || (claims.Type != TypeAccess && claims.Type != TypeService) {
		return nil, errors.New("auth: invalid token claims")
	}
	return claims, nil
}

type ctxKey struct{}

// WithClaims stores claims in ctx.
func WithClaims(ctx context.Context, c *Claims) context.Context {
	return context.WithValue(ctx, ctxKey{}, c)
}

// ClaimsFrom returns the authenticated claims, or nil.
func ClaimsFrom(ctx context.Context) *Claims {
	c, _ := ctx.Value(ctxKey{}).(*Claims)
	return c
}
