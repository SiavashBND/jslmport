// Package app holds payment use cases: opening a payment intent, handling
// the gateway callback, server-side verification (on callback and by the
// periodic job) and refunds.
package app

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/siavashbnd/jslmport/services/payment-service/internal/domain"
	"github.com/siavashbnd/jslmport/shared/go/events"
	"github.com/siavashbnd/jslmport/shared/go/money"
)

// Gateway is the adapter contract every payment gateway implements
// (CLAUDE.md §2.5). Errors mean "outcome unknown, try again later"; a
// definite answer from the gateway is always a result, never an error.
type Gateway interface {
	Code() string
	// CreatePayment opens a session the user is redirected to.
	CreatePayment(ctx context.Context, req CreatePaymentReq) (CreatePaymentRes, error)
	// Verify asks the gateway, server to server, whether the session was
	// paid with exactly this amount. It must be safe to call repeatedly.
	Verify(ctx context.Context, authority string, amount money.Money) (VerifyRes, error)
	// Refund returns money of a verified payment; idempotent on RefundRef.
	Refund(ctx context.Context, req RefundReq) (RefundRes, error)
	// ParseCallback reads the browser/server callback. It never decides the
	// payment: only Verify does.
	ParseCallback(r *http.Request) (Callback, error)
}

type CreatePaymentReq struct {
	IntentID    uuid.UUID
	Amount      money.Money
	CallbackURL string
	Description string
	ExpiresAt   time.Time
}

type CreatePaymentRes struct {
	Authority   string
	RedirectURL string
}

type VerifyOutcome string

const (
	VerifyPaid    VerifyOutcome = "paid"
	VerifyNotPaid VerifyOutcome = "not_paid"
	// VerifyPending: the user has not finished at the gateway yet.
	VerifyPending VerifyOutcome = "pending"
)

type VerifyRes struct {
	Outcome   VerifyOutcome
	Reference string // with VerifyPaid
	// PaidAmount is the amount the gateway says it captured (with VerifyPaid).
	// Adapters must fill it from the gateway's own answer; a paid result
	// without it, or with another amount than the intent's, is held for review.
	PaidAmount *money.Money
	Reason     domain.FailureReason // with VerifyNotPaid
	Message    string
}

type RefundReq struct {
	Authority string
	Reference string
	Amount    money.Money
	RefundRef string
}

type RefundRes struct {
	Done      bool // false: the gateway refused the refund for good
	Reference string
	Message   string
}

// Callback is what a gateway's callback carries, as parsed by its adapter.
type Callback struct {
	Authority      string
	SignatureValid bool
	// Raw is stored as received (gateways send no card data).
	Raw map[string]any
}

// Event is an outbox entry written in the same transaction as the change.
type Event struct {
	RoutingKey string
	Envelope   events.Envelope
}

var (
	ErrDuplicate       = errors.New("already exists")
	ErrVersionConflict = errors.New("payment was changed concurrently")
	// ErrReferenceReused: a bank reference that already settled another payment.
	ErrReferenceReused = errors.New("gateway reference already used by another payment")
)

type Attempt struct {
	IntentID  uuid.UUID
	Operation string // create, verify, refund
	Outcome   string
	Message   string
	Latency   time.Duration
	CreatedAt time.Time
}

type CallbackRecord struct {
	Gateway        string
	Authority      string
	IntentID       *uuid.UUID
	Payload        map[string]any
	SignatureValid bool
	RemoteIP       string
	ReceivedAt     time.Time
}

type Repository interface {
	// CreateIntent returns ErrDuplicate when the order already has one.
	CreateIntent(ctx context.Context, in domain.Intent) error
	// Getters return nil, nil when absent.
	GetIntent(ctx context.Context, id uuid.UUID) (*domain.Intent, error)
	GetIntentByOrder(ctx context.Context, orderID uuid.UUID) (*domain.Intent, error)
	GetIntentByAuthority(ctx context.Context, gateway, authority string) (*domain.Intent, error)
	// SaveIntent stores in if its version is still prevVersion, with its
	// events, in one transaction; ErrVersionConflict otherwise.
	SaveIntent(ctx context.Context, in domain.Intent, prevVersion int, evs []Event) error
	// OpenIntents lists created/redirected intents untouched since before,
	// or already past their expiry, oldest first.
	OpenIntents(ctx context.Context, before, now time.Time, limit int) ([]domain.Intent, error)

	AddAttempt(ctx context.Context, a Attempt) error
	AddCallback(ctx context.Context, c CallbackRecord) error

	// CreateRefund inserts r, or returns the refund already stored under
	// r.RefundRef (and false).
	CreateRefund(ctx context.Context, r domain.Refund) (domain.Refund, bool, error)
	Refunds(ctx context.Context, paymentID uuid.UUID) ([]domain.Refund, error)
	// CompleteRefund marks r completed and saves the intent (optimistic
	// lock) with its events, in one transaction.
	CompleteRefund(ctx context.Context, r domain.Refund, in domain.Intent, prevVersion int, evs []Event) error
	FailRefund(ctx context.Context, r domain.Refund) error
}
