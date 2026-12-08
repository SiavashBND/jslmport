// Package svcclients holds the service accounts that may obtain service
// tokens over HTTP (OAuth2-style client credentials). The registry is a JSON
// file delivered as a secret; it stores only SHA-256 hashes of the secrets,
// which are long random values, never human passwords.
//
//	{"clients": [{"id": "order-service", "secret_sha256": "<hex>", "scopes": ["pricing:consume"]}]}
package svcclients

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
)

type Client struct {
	ID           string   `json:"id"`
	SecretSHA256 string   `json:"secret_sha256"`
	Scopes       []string `json:"scopes"`
}

type Registry struct{ clients map[string]Client }

// MinSecretLen rejects weak secrets at the door.
const MinSecretLen = 32

func Load(path string) (*Registry, error) {
	b, err := os.ReadFile(path) //nolint:gosec // path comes from trusted config
	if err != nil {
		return nil, err
	}
	return Parse(b)
}

func Parse(b []byte) (*Registry, error) {
	var f struct {
		Clients []Client `json:"clients"`
	}
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("service clients: %w", err)
	}
	r := &Registry{clients: map[string]Client{}}
	for _, c := range f.Clients {
		if c.ID == "" || len(c.Scopes) == 0 {
			return nil, errors.New("service clients: every client needs an id and scopes")
		}
		if h, err := hex.DecodeString(c.SecretSHA256); err != nil || len(h) != sha256.Size {
			return nil, fmt.Errorf("service clients: %s: secret_sha256 must be 64 hex chars", c.ID)
		}
		if _, dup := r.clients[c.ID]; dup {
			return nil, fmt.Errorf("service clients: duplicate id %s", c.ID)
		}
		r.clients[c.ID] = c
	}
	return r, nil
}

// HashSecret is what the registry stores for a secret.
func HashSecret(secret string) string {
	h := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(h[:])
}

// Authenticate returns the scopes to grant, or ok=false. When requested is
// empty every allowed scope is granted; otherwise each requested scope must
// be allowed.
func (r *Registry) Authenticate(id, secret string, requested []string) (scopes []string, ok bool) {
	if r == nil {
		return nil, false
	}
	c, found := r.clients[id]
	// Compare even when the id is unknown so timing does not reveal ids.
	want := c.SecretSHA256
	if !found {
		want = HashSecret("unknown-client")
	}
	got := HashSecret(secret)
	match := subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
	if !found || !match || len(secret) < MinSecretLen {
		return nil, false
	}
	if len(requested) == 0 {
		return slices.Clone(c.Scopes), true
	}
	for _, s := range requested {
		if !slices.Contains(c.Scopes, s) {
			return nil, false
		}
	}
	return slices.Clone(requested), true
}
