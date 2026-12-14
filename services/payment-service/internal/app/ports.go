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
	// Inquire reads what the bank holds for a payment without changing it
	// (no verify, no settle). Used by nightly reconciliation only.
	Inquire(ctx context.Context, authority string) (InquiryRes, error)
}

// BankStatus is the bank's view of one payment session.
type BankStatus string

const (
	BankPaid    BankStatus = "paid"     // money taken
	BankNotPaid BankStatus = "not_paid" // declined, cancelled, abandoned
	BankPending BankStatus = "pending"  // still open at the bank
	BankUnknown BankStatus = "unknown"  // the bank has no such session
)

type InquiryRes struct {
	Status    BankStatus
	Amount    money.Money // the amount taken, with BankPaid
	Refunded  int64       // total refunded, minor units
	Reference string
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
	// DueRefunds lists queued refunds whose next attempt is due.
	DueRefunds(ctx context.Context, now time.Time, limit int) ([]domain.Refund, error)
	DeferRefund(ctx context.Context, id uuid.UUID, attempts int, next time.Time, lastError string) error
	OldestPendingRefund(ctx context.Context) (*time.Time, error)

	// Reconciliation with the bank.
	ListIntents(ctx context.Context, from, to time.Time, after *Cursor, limit int) ([]domain.Intent, error)
	StartRun(ctx context.Context, run RecoRun) (RecoRun, error)
	AddMismatch(ctx context.Context, m Mismatch) error
	FinishRun(ctx context.Context, run RecoRun) error
	Runs(ctx context.Context, limit int) ([]RecoRun, error)
	Mismatches(ctx context.Context, runID int64) ([]Mismatch, error)
	LastCompletedRun(ctx context.Context) (*RecoRun, error)
}

// Cursor is the position after the last item of a page (oldest first).
type Cursor struct {
	CreatedAt time.Time
	ID        uuid.UUID
}

// RecoRun is one reconciliation of our payments against the bank.
type RecoRun struct {
	ID         int64      `json:"id"`
	WindowFrom time.Time  `json:"window_from"`
	WindowTo   time.Time  `json:"window_to"`
	Trigger    string     `json:"trigger"` // schedule | manual
	StartedBy  *string    `json:"started_by"`
	Status     string     `json:"status"` // running | completed | failed
	Checked    int        `json:"checked"`
	Mismatches int        `json:"mismatches"`
	Error      *string    `json:"error"`
	StartedAt  time.Time  `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at"`
}

// Mismatch is one difference between our record and the bank's.
type Mismatch struct {
	RunID     int64          `json:"run_id"`
	PaymentID *uuid.UUID     `json:"payment_id"`
	OrderID   *uuid.UUID     `json:"order_id"`
	Kind      string         `json:"kind"`
	Ours      map[string]any `json:"ours"`
	Bank      map[string]any `json:"bank"`
	Details   map[string]any `json:"details"`
	CreatedAt time.Time      `json:"created_at"`
}
