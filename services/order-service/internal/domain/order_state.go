// Package domain holds the order aggregate and its state machine — the only
// place that decides which status changes are allowed (CLAUDE.md §2.4).
package domain

import (
	"errors"
	"fmt"
	"slices"
)

type Status string

const (
	StatusCreated         Status = "Created"
	StatusAwaitingPayment Status = "AwaitingPayment"
	StatusPaid            Status = "Paid"
	StatusProcessing      Status = "Processing"
	StatusCompleted       Status = "Completed"
	StatusCancelled       Status = "Cancelled"
	StatusPaymentFailed   Status = "PaymentFailed"
	StatusSupplierFailed  Status = "SupplierFailed"
	StatusRefundPending   Status = "RefundPending"
	StatusRefunded        Status = "Refunded"
)

// AllStatuses in lifecycle order.
var AllStatuses = []Status{
	StatusCreated, StatusAwaitingPayment, StatusPaid, StatusProcessing, StatusCompleted,
	StatusCancelled, StatusPaymentFailed, StatusSupplierFailed, StatusRefundPending, StatusRefunded,
}

func ParseStatus(s string) (Status, bool) {
	st := Status(s)
	return st, slices.Contains(AllStatuses, st)
}

// Actor is who caused a status change.
type Actor string

const (
	ActorSystem Actor = "system"
	ActorUser   Actor = "user"
	ActorAdmin  Actor = "admin"
)

type edge struct{ from, to Status }

// transitions is the complete table of allowed status changes and who may
// cause each one. Anything absent is INVALID_TRANSITION.
var transitions = map[edge][]Actor{
	// Payment intent created.
	{StatusCreated, StatusAwaitingPayment}: {ActorSystem},
	// Cancel before payment: the user, an admin, or the 30-minute expiry.
	{StatusCreated, StatusCancelled}:         {ActorUser, ActorAdmin, ActorSystem},
	{StatusAwaitingPayment, StatusCancelled}: {ActorUser, ActorAdmin, ActorSystem},
	// Payment outcome (PaymentSucceeded / PaymentFailed events)...
	{StatusAwaitingPayment, StatusPaid}: {ActorSystem},
	// ...or, for a payment the bank captured with another amount (held for
	// review), two admins agreed to send that money back: the order is not
	// paid and is never topped up. Added in M1.10.
	{StatusAwaitingPayment, StatusPaymentFailed}: {ActorSystem, ActorAdmin},
	// Sent to provider-engine.
	{StatusPaid, StatusProcessing}: {ActorSystem},
	// provider-engine refused the order before anything was sent (product
	// withdrawn, amount or operator differs from the catalog): the money is
	// returned under the refund policy. Added in M1.7 (ADR-0013).
	{StatusPaid, StatusSupplierFailed}: {ActorSystem},
	// Supplier outcome.
	{StatusProcessing, StatusCompleted}:      {ActorSystem},
	{StatusProcessing, StatusSupplierFailed}: {ActorSystem},
	// Manual retry by an admin.
	{StatusSupplierFailed, StatusProcessing}: {ActorAdmin},
	// Refund: automatic or by an admin.
	{StatusSupplierFailed, StatusRefundPending}: {ActorSystem, ActorAdmin},
	{StatusRefundPending, StatusRefunded}:       {ActorSystem},
}

// ErrInvalidTransition is returned for any change outside the table.
var ErrInvalidTransition = errors.New("invalid transition")

// TransitionError says which change was refused and why.
type TransitionError struct {
	From, To Status
	Actor    Actor
	// ActorNotAllowed is true when the edge exists but this actor may not take it.
	ActorNotAllowed bool
}

func (e *TransitionError) Error() string {
	if e.ActorNotAllowed {
		return fmt.Sprintf("invalid transition: %s may not move an order from %s to %s", e.Actor, e.From, e.To)
	}
	return fmt.Sprintf("invalid transition: %s -> %s", e.From, e.To)
}

func (e *TransitionError) Unwrap() error { return ErrInvalidTransition }

// CheckTransition validates one status change by one actor.
func CheckTransition(from, to Status, actor Actor) error {
	actors, ok := transitions[edge{from, to}]
	if !ok {
		return &TransitionError{From: from, To: to, Actor: actor}
	}
	if !slices.Contains(actors, actor) {
		return &TransitionError{From: from, To: to, Actor: actor, ActorNotAllowed: true}
	}
	return nil
}

// Next lists the statuses reachable from s (by any actor).
func Next(s Status) []Status {
	var out []Status
	for _, to := range AllStatuses {
		if _, ok := transitions[edge{s, to}]; ok {
			out = append(out, to)
		}
	}
	return out
}

// IsTerminal reports whether no transition leaves s.
func (s Status) IsTerminal() bool { return len(Next(s)) == 0 }
