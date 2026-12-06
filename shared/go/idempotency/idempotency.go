// Package idempotency implements the Idempotency-Key contract:
//
//   - the first request with a key is executed and its response stored;
//   - a repeat with the same key and same body replays the stored response
//     (header Idempotency-Replayed: true);
//   - a repeat with the same key but a different body gets 409
//     IDEMPOTENCY_KEY_MISMATCH;
//   - a repeat while the first is still running gets 409
//     IDEMPOTENCY_REQUEST_IN_PROGRESS;
//   - 5xx responses are not stored, so the client may retry.
//
// Keys are scoped (typically by user or calling service) so that two users
// can never collide. Records are kept in Postgres (source of truth) with an
// optional Redis read-through cache — see Tiered.
package idempotency

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"time"
)

// Header is the request header carrying the key.
const Header = "Idempotency-Key"

// ReplayedHeader marks replayed responses.
const ReplayedHeader = "Idempotency-Replayed"

// DefaultTTL is how long completed records are kept.
const DefaultTTL = 24 * time.Hour

// Record is a stored idempotent request/response.
type Record struct {
	Scope       string    `json:"scope"`
	Key         string    `json:"key"`
	RequestHash string    `json:"request_hash"`
	Completed   bool      `json:"completed"`
	StatusCode  int       `json:"status_code,omitempty"`
	ContentType string    `json:"content_type,omitempty"`
	Body        []byte    `json:"body,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
}

// Store persists idempotency records.
type Store interface {
	// Reserve atomically claims (scope,key) for a request with hash. When
	// the key already exists the existing record is returned and nothing
	// is claimed (existing != nil).
	Reserve(ctx context.Context, scope, key, hash string, ttl time.Duration) (existing *Record, err error)
	// Complete stores the final response for a reserved key.
	Complete(ctx context.Context, scope, key string, status int, contentType string, body []byte, ttl time.Duration) error
	// Release removes an uncompleted reservation so the request may be retried.
	Release(ctx context.Context, scope, key string) error
}

// ErrNotReserved is returned by Complete when the key was never reserved.
var ErrNotReserved = errors.New("idempotency: key not reserved")

// Hash returns a stable fingerprint of a request.
func Hash(method, path string, body []byte) string {
	h := sha256.New()
	h.Write([]byte(method))
	h.Write([]byte{0})
	h.Write([]byte(path))
	h.Write([]byte{0})
	h.Write(body)
	return hex.EncodeToString(h.Sum(nil))
}

// ValidKey reports whether a client supplied key is acceptable
// (1..255 printable ASCII characters).
func ValidKey(k string) bool {
	if len(k) == 0 || len(k) > 255 {
		return false
	}
	for i := 0; i < len(k); i++ {
		if k[i] < 0x21 || k[i] > 0x7e {
			return false
		}
	}
	return true
}
