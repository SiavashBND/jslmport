package auth

import (
	"context"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"sync"
	"time"
)

// JWK is an RSA public key in JSON Web Key form.
type JWK struct {
	Kty string `json:"kty"`
	Kid string `json:"kid"`
	Use string `json:"use"`
	Alg string `json:"alg"`
	N   string `json:"n"`
	E   string `json:"e"`
}

// JWKSet is a JSON Web Key Set.
type JWKSet struct {
	Keys []JWK `json:"keys"`
}

// PublicJWK converts an RSA public key to a JWK with the given kid.
func PublicJWK(kid string, pub *rsa.PublicKey) JWK {
	return JWK{
		Kty: "RSA", Kid: kid, Use: "sig", Alg: "RS256",
		N: base64.RawURLEncoding.EncodeToString(pub.N.Bytes()),
		E: base64.RawURLEncoding.EncodeToString(big.NewInt(int64(pub.E)).Bytes()),
	}
}

// Thumbprint returns the RFC 7638 SHA-256 thumbprint of pub (used as kid).
func Thumbprint(pub *rsa.PublicKey) string {
	j := PublicJWK("", pub)
	// Members in lexicographic order, no whitespace (RFC 7638 §3).
	canon := fmt.Sprintf(`{"e":%q,"kty":"RSA","n":%q}`, j.E, j.N)
	sum := sha256.Sum256([]byte(canon))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func (j JWK) publicKey() (*rsa.PublicKey, error) {
	if j.Kty != "RSA" {
		return nil, errors.New("auth: unsupported key type")
	}
	n, err := base64.RawURLEncoding.DecodeString(j.N)
	if err != nil {
		return nil, err
	}
	e, err := base64.RawURLEncoding.DecodeString(j.E)
	if err != nil {
		return nil, err
	}
	return &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(new(big.Int).SetBytes(e).Int64())}, nil
}

// RemoteKeySet fetches and caches a JWKS over HTTP. An unknown kid triggers a
// refresh at most once per MinRefresh, so a key rotation is picked up quickly
// without letting bad tokens hammer identity-service.
type RemoteKeySet struct {
	URL        string
	Client     *http.Client
	TTL        time.Duration // default 10m
	MinRefresh time.Duration // default 30s

	mu        sync.Mutex
	keys      map[string]*rsa.PublicKey
	fetchedAt time.Time
}

func (r *RemoteKeySet) Key(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ttl, minRefresh := r.TTL, r.MinRefresh
	if ttl == 0 {
		ttl = 10 * time.Minute
	}
	if minRefresh == 0 {
		minRefresh = 30 * time.Second
	}
	age := time.Since(r.fetchedAt)
	if k, ok := r.keys[kid]; ok && age < ttl {
		return k, nil
	}
	if r.keys == nil || age >= minRefresh {
		if err := r.refresh(ctx); err != nil {
			if k, ok := r.keys[kid]; ok { // serve stale on fetch failure
				return k, nil
			}
			return nil, err
		}
	}
	if k, ok := r.keys[kid]; ok {
		return k, nil
	}
	return nil, ErrUnknownKey
}

func (r *RemoteKeySet) refresh(ctx context.Context) error {
	c := r.Client
	if c == nil {
		c = &http.Client{Timeout: 5 * time.Second}
	}
	// URL comes from service configuration (the identity JWKS endpoint), not user input.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.URL, nil) //nolint:gosec // G704: configured URL
	if err != nil {
		return err
	}
	resp, err := c.Do(req) //nolint:gosec // G704: configured URL
	if err != nil {
		return fmt.Errorf("auth: fetch jwks: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("auth: fetch jwks: status %d", resp.StatusCode)
	}
	var set JWKSet
	if err := json.NewDecoder(resp.Body).Decode(&set); err != nil {
		return fmt.Errorf("auth: decode jwks: %w", err)
	}
	keys := make(map[string]*rsa.PublicKey, len(set.Keys))
	for _, j := range set.Keys {
		if j.Use != "" && j.Use != "sig" {
			continue
		}
		if k, err := j.publicKey(); err == nil {
			keys[j.Kid] = k
		}
	}
	r.keys, r.fetchedAt = keys, time.Now()
	return nil
}
