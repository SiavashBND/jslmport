// Package app holds order use cases: placing an order from a quote, reading
// orders and their timeline, cancelling, and admin retry/refund.
package app

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/siavashbnd/jslmport/services/order-service/internal/domain"
	"github.com/siavashbnd/jslmport/shared/go/events"
	"github.com/siavashbnd/jslmport/shared/go/money"
)

// Quote is what order-service reads from pricing-service.
type Quote struct {
	ID                uuid.UUID
	UserID            uuid.UUID
	ProductID         uuid.UUID
	Product           QuoteProduct
	FaceValue         money.Money
	PayAmount         money.Money
	FxRateID          uuid.UUID
	FxRate            string
	Breakdown         json.RawMessage
	ExpiresAt         time.Time
	ConsumedAt        *time.Time
	ConsumedByOrderID *uuid.UUID
}

type QuoteProduct struct {
	Code         string `json:"code"`
	Type         string `json:"type"`
	OperatorCode string `json:"operator_code"`
	NameFA       string `json:"name_fa"`
	NamePRS      string `json:"name_prs"`
	NamePS       string `json:"name_ps"`
	NameEN       string `json:"name_en"`
	DataMB       *int   `json:"data_mb"`
	ValidityDays *int   `json:"validity_days"`
}

// Pricing is pricing-service's internal API. Business refusals come back as
// *apperr.Error carrying pricing's own code (QUOTE_EXPIRED, …).
type Pricing interface {
	// Quote returns nil, nil when the quote does not exist.
	Quote(ctx context.Context, id uuid.UUID) (*Quote, error)
	Consume(ctx context.Context, quoteID, orderID, userID uuid.UUID) (*Quote, error)
}

// Catalog detects the operator of a recipient number. It returns "" when
// no active operator matches.
type Catalog interface {
	DetectOperator(ctx context.Context, msisdn string) (string, error)
}

// PaymentRequest asks payment-service to open the payment of an order.
type PaymentRequest struct {
	OrderID   uuid.UUID
	UserID    uuid.UUID
	Amount    money.Money
	Gateway   string // empty: payment-service's default
	ReturnURL string
}

// PaymentIntent is what order-service needs from payment-service's answer.
type PaymentIntent struct {
	ID          uuid.UUID `json:"id"`
	Status      string    `json:"status"`
	RedirectURL *string   `json:"redirect_url"`
	// Set when the payment is held for review: why, and what the bank
	// reported as captured (nil when it did not confirm an amount).
	ReviewReason *string      `json:"review_reason"`
	PaidAmount   *money.Money `json:"paid_amount"`
}

// Payments is payment-service's internal API. It is idempotent per order:
// asking again returns the same intent.
type Payments interface {
	CreateIntent(ctx context.Context, req PaymentRequest) (*PaymentIntent, error)
	// GetIntent reads a payment's current status.
	GetIntent(ctx context.Context, id uuid.UUID) (*PaymentIntent, error)
}

// RiskGuard is re-checked by Repository.Create inside its transaction,
// under per-user and per-recipient locks.
type RiskGuard struct {
	Query  RiskQuery
	Limits RiskLimits
	Amount money.Money
}

// Check judges stats against the limits.
func (g RiskGuard) Check(st RiskStats) error { return g.Limits.Judge(st, g.Amount) }

// SaveExtras are written in the same transaction as a status change.
type SaveExtras struct {
	Audit    *AuditEntry
	Approval *RefundApproval // a decided refund request
}

// Event is an outbox entry written in the same transaction as the change.
type Event struct {
	RoutingKey string
	Envelope   events.Envelope
}

var (
	ErrDuplicate       = errors.New("order already exists")
	ErrVersionConflict = errors.New("order was changed concurrently")
)

type ListQuery struct {
	UserID *uuid.UUID
	Status *domain.Status
	// Stuck: waiting on a person (SupplierFailed, held, top-up under
	// review) or Paid/Processing/RefundPending for longer than StuckAfter.
	Stuck      bool
	Held       bool
	StuckAfter time.Time
	// OrderNo: the full order number (exact) or, from the short reference
	// in SMS (#123), its suffix "-000123".
	OrderNo       string
	OrderNoSuffix string
	After         *Cursor
	Limit         int
}

// Cursor is the position after the last item of a page (newest first).
type Cursor struct {
	CreatedAt time.Time
	ID        uuid.UUID
}

type Repository interface {
	NextOrderSeq(ctx context.Context) (int64, error)
	// Create stores a new order with its first history row and events.
	// Returns ErrDuplicate when the id or (user, key) already exists.
	// The guard is checked in the transaction; its refusal is returned as is.
	Create(ctx context.Context, o domain.Order, h domain.StatusChange, evs []Event, guard RiskGuard) error
	// Get returns nil, nil when absent.
	Get(ctx context.Context, id uuid.UUID) (*domain.Order, error)
	// Save stores o if its version is still prevVersion (optimistic lock),
	// with the history row and the events, in one transaction.
	Save(ctx context.Context, o domain.Order, prevVersion int, h domain.StatusChange, evs []Event, x SaveExtras) error
	// SaveSaga stores saga bookkeeping (no status change, no history row)
	// if the version is still prevVersion, with events and an audit entry.
	SaveSaga(ctx context.Context, o domain.Order, prevVersion int, evs []Event, x SaveExtras) error
	// DueDispatch lists Paid, not held orders whose hand-over is due.
	DueDispatch(ctx context.Context, now time.Time, limit int) ([]uuid.UUID, error)
	// ListWindow pages orders created in [from, to), oldest first.
	ListWindow(ctx context.Context, from, to time.Time, after *Cursor, limit int) ([]domain.Order, error)
	List(ctx context.Context, q ListQuery) ([]domain.Order, error)
	History(ctx context.Context, id uuid.UUID) ([]domain.StatusChange, error)
	// UnpaidBefore lists Created/AwaitingPayment orders created before t.
	UnpaidBefore(ctx context.Context, t time.Time, limit int) ([]uuid.UUID, error)

	// Fraud controls.
	RiskStats(ctx context.Context, q RiskQuery) (RiskStats, error)
	RecordRisk(ctx context.Context, e RiskEvent) error
	ListRiskEvents(ctx context.Context, since time.Time, limit int) ([]RiskEvent, error)
	// ActiveBlock returns the block in force for (kind, value), or nil.
	ActiveBlock(ctx context.Context, kind, value string, now time.Time) (*BlockEntry, error)
	AddBlock(ctx context.Context, e BlockEntry, audit *AuditEntry) (int64, error)
	ListBlocks(ctx context.Context, kind, value string, limit int) ([]BlockEntry, error)

	// Admin audit (append-only, hash-chained).
	ListAudit(ctx context.Context, targetType, targetID string, limit int) ([]AuditEntry, error)
	WalkAudit(ctx context.Context, fn func(AuditEntry) bool) error

	// Two-person refunds. CreateRefundApproval returns ErrDuplicate when one is pending.
	CreateRefundApproval(ctx context.Context, ra RefundApproval, audit *AuditEntry) error
	PendingRefundApproval(ctx context.Context, orderID uuid.UUID) (*RefundApproval, error)
	PendingApproval(ctx context.Context, orderID uuid.UUID, kind string) (*RefundApproval, error)
	ListApprovals(ctx context.Context, q ApprovalQuery) ([]RefundApproval, error)
	Stats(ctx context.Context, since, stuckBefore time.Time) (Stats, error)
	DecideRefundApproval(ctx context.Context, ra RefundApproval, audit *AuditEntry) error

	// Three-way reconciliation.
	StartRun(ctx context.Context, run RecoRun) (RecoRun, error)
	AddMismatch(ctx context.Context, m Mismatch) error
	FinishRun(ctx context.Context, run RecoRun) error
	Runs(ctx context.Context, limit int) ([]RecoRun, error)
	Mismatches(ctx context.Context, runID int64) ([]Mismatch, error)
	LastCompletedRun(ctx context.Context) (*RecoRun, error)
}

// Providers is provider-engine's internal API.
type Providers interface {
	// Submit hands a paid order over. Idempotent per order: asking again
	// returns the same supplier order and never tops up twice.
	Submit(ctx context.Context, req SupplierRequest) (*SupplierOrder, error)
	// Retry asks provider-engine to send again after a definitive failure.
	// bearer is the calling admin service account's token: order-service's
	// own account may not retry (least privilege, ADR-0012).
	Retry(ctx context.Context, bearer string, supplierOrderID uuid.UUID, idemKey, adminID, reason string) (*SupplierOrder, error)
	// List pages supplier orders created in [from, to).
	List(ctx context.Context, from, to time.Time, cursor string) ([]SupplierOrder, string, error)
}

type SupplierRequest struct {
	OrderID         uuid.UUID
	ProductID       uuid.UUID
	RecipientMSISDN string
	FaceValue       money.Money
	// IdempotencyKey: empty means one per order. A retry after a refusal
	// uses a new key, or provider-engine would replay the old refusal.
	IdempotencyKey string
}

// SupplierOrder is what order-service reads from provider-engine.
type SupplierOrder struct {
	ID                uuid.UUID          `json:"id"`
	OrderID           uuid.UUID          `json:"order_id"`
	FaceValue         money.Money        `json:"face_value"`
	Status            string             `json:"status"`
	ProviderCode      *string            `json:"provider_code"`
	ProviderReference *string            `json:"provider_reference"`
	Error             *SupplierErrorInfo `json:"error"`
}

type SupplierErrorInfo struct {
	Code      string `json:"code"`
	Retryable bool   `json:"retryable"`
	Message   string `json:"message"`
}

// PaymentRecord is what reconciliation reads from payment-service.
type PaymentRecord struct {
	ID             uuid.UUID   `json:"id"`
	OrderID        uuid.UUID   `json:"order_id"`
	UserID         uuid.UUID   `json:"user_id"`
	Amount         money.Money `json:"amount"`
	RefundedAmount money.Money `json:"refunded_amount"`
	Status         string      `json:"status"`
}

// PaymentLister pages payment-service's payments created in [from, to).
type PaymentLister interface {
	ListPayments(ctx context.Context, from, to time.Time, cursor string) ([]PaymentRecord, string, error)
}

// Stats feeds the admin dashboard: orders created since a time, by status,
// and what waits on a person now.
type Stats struct {
	Since    time.Time      `json:"since"`
	ByStatus map[string]int `json:"by_status"`
	Total    int            `json:"total"`
	Held     int            `json:"held"`
	Stuck    int            `json:"stuck"`
	// PendingApprovals: refund and release requests waiting for a second person.
	PendingApprovals int `json:"pending_approvals"`
}
