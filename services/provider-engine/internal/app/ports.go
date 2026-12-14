// Package app holds provider-engine use cases: accepting a top-up, sending
// it to a supplier exactly once, learning its outcome by status queries,
// manual retries by an admin, supplier health and nightly reconciliation.
package app

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/siavashbnd/jslmport/services/provider-engine/internal/domain"
	"github.com/siavashbnd/jslmport/shared/go/events"
	"github.com/siavashbnd/jslmport/shared/go/money"
)

// Provider is the standard supplier contract (CLAUDE.md §2.6). The engine
// depends only on this; order-service knows nothing about suppliers.
//
// Error semantics matter for money: CreateOrder returns an error wrapping
// ErrNotSent only when the request provably never reached the supplier.
// Any other error means "may or may not have been executed": the engine
// then never sends again, it asks GetOrderStatus until the answer is final.
type Provider interface {
	Code() string
	GetProducts(ctx context.Context) ([]ProviderProduct, error)
	GetPrices(ctx context.Context) ([]ProviderPrice, error)
	// CreateOrder must be idempotent on req.Ref at the supplier.
	CreateOrder(ctx context.Context, req TopupRequest) (domain.Result, error)
	// GetOrderStatus answers ResultNotFound when the supplier has no record.
	GetOrderStatus(ctx context.Context, ref string) (domain.Result, error)
	CancelOrder(ctx context.Context, ref string) error
	// ParseCallback validates the callback's signature. A callback never
	// decides an outcome: it only makes the engine ask GetOrderStatus.
	ParseCallback(ctx context.Context, r *http.Request) (Callback, error)
	Health(ctx context.Context) error
}

// ErrNotSent: the request definitely did not reach the supplier.
var ErrNotSent = errors.New("request was not sent to the supplier")

type TopupRequest struct {
	Ref       string // idempotency reference at the supplier
	SKU       string
	MSISDN    string
	FaceValue money.Money
}

type ProviderProduct struct {
	SKU          string       `json:"provider_sku"`
	OperatorCode string       `json:"operator_code"`
	FaceValue    money.Money  `json:"face_value"`
	Cost         *money.Money `json:"cost,omitempty"`
}

type ProviderPrice struct {
	SKU  string      `json:"provider_sku"`
	Cost money.Money `json:"cost"`
}

type Callback struct {
	Ref            string
	SignatureValid bool
	Raw            map[string]any
}

// Catalog is catalog-service's API (reference data only).
type Catalog interface {
	// Product returns nil, nil when it does not exist.
	Product(ctx context.Context, id uuid.UUID) (*Product, error)
	// Mappings lists the product's suppliers, lowest priority first.
	Mappings(ctx context.Context, productID uuid.UUID) ([]Mapping, error)
	// DetectOperator returns "" when the number belongs to no active operator.
	DetectOperator(ctx context.Context, msisdn string) (string, error)
}

type Product struct {
	ID           uuid.UUID
	OperatorCode string
	FaceValue    money.Money
	Status       string
}

type Mapping struct {
	ProviderCode string `json:"provider_code"`
	ProviderSKU  string `json:"provider_sku"`
	Priority     int    `json:"priority"`
	Active       bool   `json:"active"`
}

// Event is an outbox entry written in the same transaction as the change.
type Event struct {
	RoutingKey string
	Envelope   events.Envelope
}

var (
	ErrDuplicate       = errors.New("already exists")
	ErrVersionConflict = errors.New("changed concurrently")
)

type CallbackRecord struct {
	ProviderCode   string
	Ref            string
	Payload        map[string]any
	SignatureValid bool
	RemoteIP       string
	ReceivedAt     time.Time
}

type HealthRecord struct {
	ProviderCode string    `json:"provider_code"`
	Healthy      bool      `json:"healthy"`
	LastError    *string   `json:"last_error"`
	CheckedAt    time.Time `json:"checked_at"`
}

type RecoRun struct {
	ID         int64      `json:"id"`
	WindowFrom time.Time  `json:"window_from"`
	WindowTo   time.Time  `json:"window_to"`
	Trigger    string     `json:"trigger"`
	StartedBy  string     `json:"started_by"`
	StartedAt  time.Time  `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at"`
	Checked    int        `json:"checked"`
	Mismatches int        `json:"mismatches"`
	Errors     int        `json:"errors"`
}

type Mismatch struct {
	RunID        int64          `json:"run_id"`
	RequestID    uuid.UUID      `json:"request_id"`
	RequestRef   string         `json:"request_ref"`
	ProviderCode string         `json:"provider_code"`
	Kind         string         `json:"kind"`
	Ours         string         `json:"ours"`
	Theirs       string         `json:"theirs"`
	Details      map[string]any `json:"details"`
	CreatedAt    time.Time      `json:"created_at"`
}

type Repository interface {
	// CreateOrder stores a new supplier order with its first request and
	// events in one transaction; ErrDuplicate when the order already has one.
	CreateOrder(ctx context.Context, o domain.Order, r domain.Request, evs []Event) error
	// Getters return nil, nil when absent.
	GetOrder(ctx context.Context, id uuid.UUID) (*domain.Order, error)
	GetOrderByOrderID(ctx context.Context, orderID uuid.UUID) (*domain.Order, error)
	// ListOrders pages supplier orders created in [from, to) by (created_at, id).
	ListOrders(ctx context.Context, from, to time.Time, after *Cursor, limit int) ([]domain.Order, error)
	Requests(ctx context.Context, supplierOrderID uuid.UUID) ([]domain.Request, error)
	GetRequestByRef(ctx context.Context, ref string) (*domain.Request, error)
	// AddRequest stores a manual retry: the order (optimistic lock) and the
	// new request with its events. The database refuses a second live
	// request for an order (ErrDuplicate).
	AddRequest(ctx context.Context, o domain.Order, prevVersion int, r domain.Request, evs []Event) error
	// ClaimPending marks up to limit pending requests as sent (committed)
	// and returns them: only after that may the supplier be called.
	ClaimPending(ctx context.Context, now time.Time, limit int) ([]domain.Request, error)
	// DuePolls lists open requests whose next status query is due.
	DuePolls(ctx context.Context, now time.Time, limit int) ([]domain.Request, error)
	// SaveRequest stores r if its version is still prevVersion, and, when o
	// is given, the order (also optimistic) and events, in one transaction.
	SaveRequest(ctx context.Context, r domain.Request, prevVersion int, o *domain.Order, prevOrderVersion int, evs []Event) error

	AddCallback(ctx context.Context, c CallbackRecord) error
	SetHealth(ctx context.Context, h HealthRecord) error
	Health(ctx context.Context) ([]HealthRecord, error)
	// SuccessRatio is succeeded/(succeeded+failed) over requests completed
	// since; nil without any.
	SuccessRatio(ctx context.Context, provider string, since time.Time) (*float64, error)

	// RequestsCreatedBetween lists requests that left this service in [from, to).
	RequestsCreatedBetween(ctx context.Context, from, to time.Time) ([]domain.Request, error)
	// StartRun returns ErrDuplicate when the nightly run of that window exists.
	StartRun(ctx context.Context, r RecoRun) (int64, error)
	AddMismatch(ctx context.Context, m Mismatch) error
	FinishRun(ctx context.Context, id int64, checked, mismatches, errs int, at time.Time) error
	Runs(ctx context.Context, limit int) ([]RecoRun, error)
	Mismatches(ctx context.Context, runID int64) ([]Mismatch, error)
}

// Cursor is the position after the last item of a page (oldest first).
type Cursor struct {
	CreatedAt time.Time
	ID        uuid.UUID
}
