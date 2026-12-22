// Package domain holds payment intents and their status rules. It has no
// database, HTTP or gateway dependencies.
package domain

import (
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/siavashbnd/jslmport/shared/go/money"
)

type Status string

const (
	// Created: stored, the gateway session is not open yet (or opening failed
	// and will be retried by the next create call).
	StatusCreated Status = "created"
	// Redirected: the gateway session is open and the user was sent to it.
	StatusRedirected        Status = "redirected"
	StatusSucceeded         Status = "succeeded"
	StatusFailed            Status = "failed"
	StatusExpired           Status = "expired"
	StatusPartiallyRefunded Status = "partially_refunded"
	StatusRefunded          Status = "refunded"
	// NeedsReview: the bank reported a payment that does not match the locked
	// amount (or did not confirm the amount). Neither paid nor failed until a
	// person decides; nothing is topped up and the order is not cancelled.
	StatusNeedsReview Status = "needs_review"
)

// ReviewReason says why a payment is held for review.
type ReviewReason string

const (
	ReviewAmountMismatch     ReviewReason = "amount_mismatch"
	ReviewAmountNotConfirmed ReviewReason = "amount_not_confirmed"
	ReviewReferenceReused    ReviewReason = "reference_reused"
)

// FailureReason values match the PaymentFailed event contract.
type FailureReason string

const (
	ReasonCancelledByUser FailureReason = "cancelled_by_user"
	ReasonDeclined        FailureReason = "declined"
	ReasonVerifyFailed    FailureReason = "verify_failed"
	ReasonExpired         FailureReason = "expired"
	ReasonGatewayError    FailureReason = "gateway_error"
)

// DefaultTTL is how long the user has to finish paying. It is shorter than
// order-service's 30-minute unpaid timeout, so a payment can never succeed
// after its order was cancelled for being unpaid.
const DefaultTTL = 20 * time.Minute

var transitions = map[Status][]Status{
	StatusCreated:    {StatusRedirected, StatusExpired},
	StatusRedirected: {StatusSucceeded, StatusFailed, StatusExpired, StatusNeedsReview},
	// Resolved only by people (two-person approval at order-service): the
	// money the bank captured goes back to the buyer.
	StatusNeedsReview:       {StatusSucceeded, StatusFailed, StatusPartiallyRefunded, StatusRefunded},
	StatusSucceeded:         {StatusPartiallyRefunded, StatusRefunded},
	StatusPartiallyRefunded: {StatusPartiallyRefunded, StatusRefunded},
}

// ErrInvalidTransition is wrapped by every refused status change.
var ErrInvalidTransition = errors.New("invalid payment status transition")

func CanTransition(from, to Status) bool {
	for _, s := range transitions[from] {
		if s == to {
			return true
		}
	}
	return false
}

// IsOpen reports whether the payment's outcome is still unknown.
func (s Status) IsOpen() bool { return s == StatusCreated || s == StatusRedirected }

// IsPaid reports whether money was captured (refunds included).
func (s Status) IsPaid() bool {
	return s == StatusSucceeded || s == StatusPartiallyRefunded || s == StatusRefunded
}

type Intent struct {
	ID               uuid.UUID
	OrderID          uuid.UUID
	UserID           uuid.UUID
	Amount           money.Money
	RefundedAmount   int64
	Gateway          string
	Status           Status
	Authority        *string
	RedirectURL      *string
	ReturnURL        string
	GatewayReference *string
	FailureReason    *FailureReason
	GatewayMessage   *string
	CorrelationID    string
	Version          int
	ExpiresAt        time.Time
	CreatedAt        time.Time
	UpdatedAt        time.Time
	VerifiedAt       *time.Time
	ReviewReason     *ReviewReason
	PaidAmount       *int64 // what the bank reported as paid, when it did
}

func (in *Intent) move(to Status, now time.Time) error {
	if !CanTransition(in.Status, to) {
		return fmt.Errorf("%w: %s -> %s", ErrInvalidTransition, in.Status, to)
	}
	in.Status, in.UpdatedAt = to, now
	return nil
}

// Redirect records the gateway session the user is sent to.
func (in *Intent) Redirect(authority, redirectURL string, now time.Time) error {
	if authority == "" || redirectURL == "" {
		return errors.New("gateway returned no authority or redirect url")
	}
	if err := in.move(StatusRedirected, now); err != nil {
		return err
	}
	in.Authority, in.RedirectURL = &authority, &redirectURL
	return nil
}

// Succeed records a server-side verified payment.
func (in *Intent) Succeed(reference string, now time.Time) error {
	if reference == "" {
		return errors.New("verified payment has no gateway reference")
	}
	if err := in.move(StatusSucceeded, now); err != nil {
		return err
	}
	in.GatewayReference, in.VerifiedAt = &reference, &now
	return nil
}

// Hold parks a payment the bank reported in a way that does not match the
// locked price. paid is what the bank said was paid (nil when unknown).
func (in *Intent) Hold(reason ReviewReason, reference string, paid *int64, message string, now time.Time) error {
	if err := in.move(StatusNeedsReview, now); err != nil {
		return err
	}
	in.ReviewReason, in.PaidAmount = &reason, paid
	if reference != "" {
		in.GatewayReference = &reference
	}
	if message != "" {
		in.GatewayMessage = &message
	}
	return nil
}

// Fail closes the payment unpaid. ReasonExpired moves it to expired.
func (in *Intent) Fail(reason FailureReason, message string, now time.Time) error {
	to := StatusFailed
	if reason == ReasonExpired {
		to = StatusExpired
	}
	if err := in.move(to, now); err != nil {
		return err
	}
	in.FailureReason = &reason
	if message != "" {
		in.GatewayMessage = &message
	}
	return nil
}

// Captured is what the bank holds for this payment: the locked amount, or,
// for a payment held because the bank reported another amount, that amount.
// It is zero when nothing was captured or the amount is unknown.
func (in *Intent) Captured() int64 {
	switch {
	case in.ReviewReason != nil && in.PaidAmount != nil:
		return *in.PaidAmount
	case in.ReviewReason != nil:
		return 0 // held without a confirmed amount: nothing to send back automatically
	case in.Status.IsPaid():
		return in.Amount.Amount
	}
	return 0
}

// Refundable is what is left to refund, in minor units. A payment held for
// review can be refunded only up to what the bank reported as captured.
func (in *Intent) Refundable() int64 {
	if !in.Status.IsPaid() && in.Status != StatusNeedsReview {
		return 0
	}
	return max(in.Captured()-in.RefundedAmount, 0)
}

// ApplyRefund adds a completed refund.
func (in *Intent) ApplyRefund(amount int64, now time.Time) error {
	if amount <= 0 || amount > in.Refundable() {
		return fmt.Errorf("refund of %d exceeds the refundable %d", amount, in.Refundable())
	}
	to := StatusPartiallyRefunded
	if in.RefundedAmount+amount == in.Captured() {
		to = StatusRefunded
	}
	if err := in.move(to, now); err != nil {
		return err
	}
	in.RefundedAmount += amount
	return nil
}

// Expired reports whether the user's time to pay is over.
func (in *Intent) Expired(now time.Time) bool { return !now.Before(in.ExpiresAt) }

type RefundStatus string

const (
	RefundPending   RefundStatus = "pending"
	RefundCompleted RefundStatus = "completed"
	RefundFailed    RefundStatus = "failed"
)

type Refund struct {
	ID               uuid.UUID
	PaymentID        uuid.UUID
	RefundRef        string
	Amount           money.Money
	Reason           string
	Status           RefundStatus
	GatewayReference *string
	FailureReason    *string
	CreatedAt        time.Time
	CompletedAt      *time.Time
	// RequestedBy: admin_api (synchronous) or order_event (queued; the
	// refund worker sends it).
	RequestedBy   string
	Attempts      int
	NextAttemptAt *time.Time
	LastError     *string
}
