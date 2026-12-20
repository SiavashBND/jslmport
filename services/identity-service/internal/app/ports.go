// Package app holds identity's use cases. It depends on ports (interfaces)
// implemented by adapters; tests use in-memory fakes.
package app

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/siavashbnd/jslmport/services/identity-service/internal/domain"
	"github.com/siavashbnd/jslmport/shared/go/events"
	"github.com/siavashbnd/jslmport/shared/go/ratelimit"
)

// OTPStore keeps hashed codes (Redis: otp:{phone}).
type OTPStore interface {
	Save(ctx context.Context, phone, hash string, ttl time.Duration) error
	// Check atomically counts an attempt and consumes the code when hash matches.
	Check(ctx context.Context, phone, hash string, maxAttempts int) (result domain.OTPCheck, attempts int, err error)
}

// RateLimiter counts hits against a list of limits.
type RateLimiter interface {
	Allow(ctx context.Context, subject string, limits ...ratelimit.Limit) (ratelimit.Result, error)
}

// SMSSender delivers OTP messages.
type SMSSender interface {
	Send(ctx context.Context, phone, text string) error
}

// Revocations marks sessions revoked for the lifetime of their access tokens.
type Revocations interface {
	Revoke(ctx context.Context, sessionID string, ttl time.Duration) error
	IsRevoked(ctx context.Context, sessionID string) (bool, error)
}

// Locks are temporary login locks (Redis keys with a TTL).
type Locks interface {
	Lock(ctx context.Context, key string, ttl time.Duration) error
	// LockedFor returns how long the key stays locked (0 when not locked).
	LockedFor(ctx context.Context, key string) (time.Duration, error)
}

// AccessToken is a signed JWT.
type AccessToken struct {
	Token     string
	ExpiresIn time.Duration
}

// TokenIssuer signs access tokens.
type TokenIssuer interface {
	IssueAccess(user domain.User, sessionID uuid.UUID, roles []string) (AccessToken, error)
}

// Repository gives access to identity data; Tx runs fn in one transaction.
type Repository interface {
	Tx(ctx context.Context, fn func(TxRepo) error) error
	TxRepo
}

// TxRepo are the operations usable inside or outside a transaction.
type TxRepo interface {
	UserByPhone(ctx context.Context, phone string) (*domain.User, error)
	UserByID(ctx context.Context, id uuid.UUID) (*domain.User, error)
	ListUsers(ctx context.Context, after *UserCursor, limit int) ([]domain.User, error)
	CreateUser(ctx context.Context, u domain.User) error
	AssignRole(ctx context.Context, userID uuid.UUID, role string) error
	RolesAndPermissions(ctx context.Context, userID uuid.UUID) (roles, permissions []string, err error)

	UpsertDevice(ctx context.Context, userID uuid.UUID, in domain.DeviceInput) (domain.Device, error)
	CreateSession(ctx context.Context, s domain.Session, refreshHash string) error
	// RefreshTokenForUpdate locks the token row and its session (nil when unknown).
	RefreshTokenForUpdate(ctx context.Context, hash string) (*domain.RefreshToken, *domain.Session, error)
	MarkRefreshUsed(ctx context.Context, hash string) error
	RotateRefresh(ctx context.Context, sessionID uuid.UUID, newHash string, expiresAt time.Time) error
	RevokeSession(ctx context.Context, sessionID uuid.UUID, reason string) error

	GetProfile(ctx context.Context, userID uuid.UUID) (*domain.Profile, error)
	SaveProfile(ctx context.Context, p domain.Profile) error
	ListAddresses(ctx context.Context, userID uuid.UUID) ([]domain.Address, error)
	CountAddresses(ctx context.Context, userID uuid.UUID) (int, error)
	CreateAddress(ctx context.Context, a domain.Address) error

	// Enqueue writes an event to the outbox (same transaction).
	Enqueue(ctx context.Context, routingKey string, env events.Envelope) error
}
