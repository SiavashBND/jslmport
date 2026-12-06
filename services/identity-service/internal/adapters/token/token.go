// Package token signs access tokens (RS256) and publishes the JWKS.
package token

import (
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"

	"github.com/siavashbnd/jslmport/services/identity-service/internal/app"
	"github.com/siavashbnd/jslmport/services/identity-service/internal/domain"
	"github.com/siavashbnd/jslmport/shared/go/auth"
)

// Signer issues access tokens with the current key. Extra public keys
// (previous keys during rotation) are still published in the JWKS.
type Signer struct {
	key       *rsa.PrivateKey
	kid       string
	extra     map[string]*rsa.PublicKey
	Issuer    string
	Audience  string
	AccessTTL time.Duration
	Now       func() time.Time
}

var _ app.TokenIssuer = (*Signer)(nil)

func NewSigner(key *rsa.PrivateKey, issuer, audience string, ttl time.Duration, extra ...*rsa.PublicKey) (*Signer, error) {
	if key.N.BitLen() < 2048 {
		return nil, errors.New("token: RSA key must be at least 2048 bits")
	}
	s := &Signer{key: key, kid: auth.Thumbprint(&key.PublicKey), Issuer: issuer, Audience: audience, AccessTTL: ttl, extra: map[string]*rsa.PublicKey{}}
	for _, k := range extra {
		s.extra[auth.Thumbprint(k)] = k
	}
	return s, nil
}

func (s *Signer) KID() string { return s.kid }

func (s *Signer) IssueAccess(u domain.User, sessionID uuid.UUID, roles []string) (app.AccessToken, error) {
	now := time.Now()
	if s.Now != nil {
		now = s.Now()
	}
	claims := auth.Claims{
		RegisteredClaims: jwt.RegisteredClaims{
			ID:        uuid.NewString(),
			Issuer:    s.Issuer,
			Subject:   u.ID.String(),
			Audience:  jwt.ClaimStrings{s.Audience},
			IssuedAt:  jwt.NewNumericDate(now),
			NotBefore: jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(s.AccessTTL)),
		},
		Type:      auth.TypeAccess,
		SessionID: sessionID.String(),
		Roles:     roles,
	}
	t := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	t.Header["kid"] = s.kid
	signed, err := t.SignedString(s.key)
	if err != nil {
		return app.AccessToken{}, err
	}
	return app.AccessToken{Token: signed, ExpiresIn: s.AccessTTL}, nil
}

// KeySet verifies tokens signed by this signer (and previous keys).
// IssueService signs a service-account token (typ=service) for /internal/*
// calls. Until admin service accounts arrive (M1.9) it is issued only by the
// `server service-token` operator command, never over HTTP.
func (s *Signer) IssueService(subject string, scopes []string, ttl time.Duration) (string, error) {
	if subject == "" || len(scopes) == 0 || ttl <= 0 || ttl > 24*time.Hour {
		return "", errors.New("token: service token needs a subject, scopes and a ttl of at most 24h")
	}
	now := time.Now()
	if s.Now != nil {
		now = s.Now()
	}
	claims := auth.Claims{
		RegisteredClaims: jwt.RegisteredClaims{
			ID:        uuid.NewString(),
			Issuer:    s.Issuer,
			Subject:   "svc:" + subject,
			Audience:  jwt.ClaimStrings{s.Audience},
			IssuedAt:  jwt.NewNumericDate(now),
			NotBefore: jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(ttl)),
		},
		Type:  auth.TypeService,
		Scope: scopes,
	}
	t := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	t.Header["kid"] = s.kid
	return t.SignedString(s.key)
}

func (s *Signer) KeySet() auth.StaticKeySet {
	ks := auth.StaticKeySet{s.kid: &s.key.PublicKey}
	for kid, k := range s.extra {
		ks[kid] = k
	}
	return ks
}

// JWKS is served at /.well-known/jwks.json.
func (s *Signer) JWKS() auth.JWKSet {
	set := auth.JWKSet{Keys: []auth.JWK{auth.PublicJWK(s.kid, &s.key.PublicKey)}}
	for kid, k := range s.extra {
		set.Keys = append(set.Keys, auth.PublicJWK(kid, k))
	}
	return set
}

// LoadPrivateKey reads a PEM (PKCS#1 or PKCS#8) RSA private key.
func LoadPrivateKey(path string) (*rsa.PrivateKey, error) {
	b, err := os.ReadFile(path) //nolint:gosec // path comes from trusted config
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(b)
	if block == nil {
		return nil, fmt.Errorf("token: no PEM block in %s", path)
	}
	if k, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return k, nil
	}
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("token: parse key: %w", err)
	}
	rk, ok := k.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("token: not an RSA key")
	}
	return rk, nil
}

// LoadPublicKey reads a PEM (PKIX) RSA public key.
func LoadPublicKey(path string) (*rsa.PublicKey, error) {
	b, err := os.ReadFile(path) //nolint:gosec // path comes from trusted config
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(b)
	if block == nil {
		return nil, fmt.Errorf("token: no PEM block in %s", path)
	}
	k, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	rk, ok := k.(*rsa.PublicKey)
	if !ok {
		return nil, errors.New("token: not an RSA public key")
	}
	return rk, nil
}
