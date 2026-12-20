package domain

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/siavashbnd/jslmport/shared/go/money"
)

// ProductSnapshot is the product as it was when the order was placed.
type ProductSnapshot struct {
	ProductID    uuid.UUID   `json:"product_id"`
	Code         string      `json:"code,omitempty"`
	Type         string      `json:"type"`
	OperatorCode string      `json:"operator_code"`
	NameFA       string      `json:"name_fa"`
	NamePRS      string      `json:"name_prs,omitempty"`
	NamePS       string      `json:"name_ps,omitempty"`
	NameEN       string      `json:"name_en"`
	FaceValue    money.Money `json:"face_value"`
	DataMB       *int        `json:"data_mb"`
	ValidityDays *int        `json:"validity_days"`
}

// PriceSnapshot is the consumed quote. Later FX changes never alter it.
type PriceSnapshot struct {
	QuoteID   uuid.UUID       `json:"quote_id"`
	FxRateID  uuid.UUID       `json:"fx_rate_id"`
	FxRate    string          `json:"fx_rate"`
	Breakdown json.RawMessage `json:"breakdown"`
	PayAmount money.Money     `json:"pay_amount"`
}

type Order struct {
	ID                uuid.UUID
	OrderNo           string
	UserID            uuid.UUID
	Status            Status
	Product           ProductSnapshot
	Price             PriceSnapshot
	RecipientMSISDN   string
	PayAmount         money.Money
	PaymentID         *uuid.UUID
	ProviderRequestID *uuid.UUID
	FailureReason     *string
	CorrelationID     string
	IdempotencyKey    string
	Saga
	Version   int
	CreatedAt time.Time
	UpdatedAt time.Time
}

// Saga is the order's bookkeeping for the steps it waits on; none of it is
// a status, and it changes without a history row.
type Saga struct {
	// HeldReason: the bank's success did not match this order. The order
	// does not move until a person decides (ADR-0013).
	HeldReason *string
	HeldAt     *time.Time
	// SupplierReview: provider-engine has the top-up under review (unknown
	// or needs_review); cleared by its final answer.
	SupplierReview   *string
	SupplierReviewAt *time.Time
	DispatchAttempts int
	NextDispatchAt   *time.Time
	DispatchError    *string
	// RetryPending: an admin retry was accepted here; its hand-over to
	// provider-engine is not confirmed yet.
	RetryPending bool
	RetryCount   int
}

// Hold reasons.
const (
	HoldAmountMismatch  = "paid_amount_mismatch"
	HoldPaymentMismatch = "payment_mismatch"
	HoldPaidAfterClose  = "paid_after_close"
)

// StatusChange is one row of order_status_history.
type StatusChange struct {
	OrderID   uuid.UUID
	From      *Status
	To        Status
	Reason    *string
	Actor     Actor
	ActorID   *string
	CreatedAt time.Time
}

// Change describes a requested status change.
type Change struct {
	To      Status
	Actor   Actor
	ActorID string
	Reason  string
	// PaymentID links the payment intent (Created → AwaitingPayment).
	PaymentID *uuid.UUID
	// SupplierOrderID links provider-engine's order (Paid → Processing).
	SupplierOrderID *uuid.UUID
}

// Apply moves the order to c.To if the state machine allows it and returns
// the history row to store with it.
func (o *Order) Apply(c Change, now time.Time) (StatusChange, error) {
	if err := CheckTransition(o.Status, c.To, c.Actor); err != nil {
		return StatusChange{}, err
	}
	from := o.Status
	o.Status, o.UpdatedAt = c.To, now
	if c.PaymentID != nil {
		id := *c.PaymentID
		o.PaymentID = &id
	}
	if c.SupplierOrderID != nil {
		id := *c.SupplierOrderID
		o.ProviderRequestID = &id
	}
	h := StatusChange{OrderID: o.ID, From: &from, To: c.To, Actor: c.Actor, CreatedAt: now}
	if c.Reason != "" {
		r := c.Reason
		h.Reason = &r
	}
	if c.ActorID != "" {
		a := c.ActorID
		h.ActorID = &a
	}
	return h, nil
}

// afghanMSISDN: +93 followed by a 9-digit national number starting with 7
// (mobile). Operator detection by prefix is catalog-service's job.
var afghanMSISDN = regexp.MustCompile(`^\+937[0-9]{8}$`)

var ErrInvalidMSISDN = errors.New("recipient must be an Afghan mobile number in E.164 (+937XXXXXXXX)")

func ValidateRecipient(msisdn string) error {
	if !afghanMSISDN.MatchString(msisdn) {
		return ErrInvalidMSISDN
	}
	return nil
}

// FormatOrderNo builds the human-facing order number, e.g. ORD-20261208-000123.
func FormatOrderNo(day time.Time, seq int64) string {
	return fmt.Sprintf("ORD-%s-%06d", day.UTC().Format("20060102"), seq)
}

// OrderRef is the short reference shown in SMS: the order number's global
// sequence without leading zeros (ORD-20261208-000123 -> 123).
func OrderRef(orderNo string) string {
	if m := orderNoRE.FindStringSubmatch(orderNo); m != nil {
		if ref := strings.TrimLeft(m[1], "0"); ref != "" {
			return ref
		}
	}
	return orderNo
}

var (
	orderNoRE  = regexp.MustCompile(`^ORD-\d{8}-(\d{6,})$`)
	orderRefRE = regexp.MustCompile(`^#?0*([1-9]\d{0,11})$`)
)

// OrderSearch turns what a person typed (a full order number, or the short
// reference from an SMS: 123 or #123) into an exact number or a suffix.
func OrderSearch(s string) (exact, suffix string, ok bool) {
	s = strings.ToUpper(strings.TrimSpace(s))
	if orderNoRE.MatchString(s) {
		return s, "", true
	}
	if m := orderRefRE.FindStringSubmatch(s); m != nil {
		n, err := strconv.ParseInt(m[1], 10, 64)
		if err == nil {
			return "", fmt.Sprintf("-%06d", n), true
		}
	}
	return "", "", false
}

// orderNamespace makes order ids deterministic per (user, Idempotency-Key):
// a retried create — even after a crash between consuming the quote and
// storing the order — maps to the same order id, so pricing's consume
// (idempotent on order id) replays instead of refusing.
var orderNamespace = uuid.MustParse("6f1d7c1e-3b0e-4c55-9a7e-6c2f1d0b8a41")

func OrderID(userID uuid.UUID, idempotencyKey string) uuid.UUID {
	return uuid.NewSHA1(orderNamespace, []byte(userID.String()+"\x00"+idempotencyKey))
}

// UnpaidTimeout: Created/AwaitingPayment orders are cancelled after this.
const UnpaidTimeout = 30 * time.Minute
