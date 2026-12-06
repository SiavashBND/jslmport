package domain

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"time"

	"github.com/google/uuid"
)

// User statuses.
const (
	UserActive  = "active"
	UserBlocked = "blocked"
)

// DefaultRole is assigned to every newly registered user.
const DefaultRole = "customer"

type User struct {
	ID          uuid.UUID
	Phone       string
	Status      string
	CountryCode string
	CreatedAt   time.Time
}

func (u User) Blocked() bool { return u.Status == UserBlocked }

// Device platforms.
var Platforms = map[string]bool{"android": true, "ios": true, "web": true}

type Device struct {
	ID       uuid.UUID
	UserID   uuid.UUID
	DeviceID string // client supplied
	Name     string
	Platform string
}

type DeviceInput struct {
	DeviceID string
	Name     string
	Platform string
}

var ErrInvalidDevice = errors.New("invalid device")

func (d DeviceInput) Validate() error {
	if d.DeviceID == "" || len(d.DeviceID) > 128 || len(d.Name) > 128 || !Platforms[d.Platform] {
		return ErrInvalidDevice
	}
	return nil
}

type Session struct {
	ID        uuid.UUID
	UserID    uuid.UUID
	DeviceID  uuid.UUID
	ExpiresAt time.Time
	RevokedAt *time.Time
}

func (s Session) Active(now time.Time) bool { return s.RevokedAt == nil && now.Before(s.ExpiresAt) }

// RefreshToken is one link in a session's rotation chain.
type RefreshToken struct {
	Hash      string
	SessionID uuid.UUID
	ExpiresAt time.Time
	UsedAt    *time.Time
}

// NewRefreshToken returns an opaque random token and the hash to store.
func NewRefreshToken() (plain, hash string, err error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", "", err
	}
	plain = base64.RawURLEncoding.EncodeToString(b)
	return plain, HashRefreshToken(plain), nil
}

// HashRefreshToken hashes a high-entropy token (no pepper needed).
func HashRefreshToken(plain string) string {
	sum := sha256.Sum256([]byte(plain))
	return hex.EncodeToString(sum[:])
}
