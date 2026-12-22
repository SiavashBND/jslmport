package domain

import (
	"errors"
	"testing"
)

// allowed is the transition table of CLAUDE.md §2.4, written out
// independently of the implementation.
var allowed = map[[2]Status][]Actor{
	{StatusCreated, StatusAwaitingPayment}:       {ActorSystem},
	{StatusCreated, StatusCancelled}:             {ActorUser, ActorAdmin, ActorSystem},
	{StatusAwaitingPayment, StatusCancelled}:     {ActorUser, ActorAdmin, ActorSystem},
	{StatusAwaitingPayment, StatusPaid}:          {ActorSystem},
	{StatusAwaitingPayment, StatusPaymentFailed}: {ActorSystem, ActorAdmin}, // admin: two-person refund of a held payment (M1.10)
	{StatusPaid, StatusProcessing}:               {ActorSystem},
	{StatusPaid, StatusSupplierFailed}:           {ActorSystem}, // ADR-0013: refused before sending
	{StatusProcessing, StatusCompleted}:          {ActorSystem},
	{StatusProcessing, StatusSupplierFailed}:     {ActorSystem},
	{StatusSupplierFailed, StatusProcessing}:     {ActorAdmin},
	{StatusSupplierFailed, StatusRefundPending}:  {ActorSystem, ActorAdmin},
	{StatusRefundPending, StatusRefunded}:        {ActorSystem},
}

var actors = []Actor{ActorSystem, ActorUser, ActorAdmin}

// TestEveryPairAndActor checks all 10×10×3 combinations against the table.
func TestEveryPairAndActor(t *testing.T) {
	for _, from := range AllStatuses {
		for _, to := range AllStatuses {
			for _, a := range actors {
				want := false
				for _, x := range allowed[[2]Status{from, to}] {
					want = want || x == a
				}
				err := CheckTransition(from, to, a)
				if (err == nil) != want {
					t.Errorf("%s -> %s by %s: allowed=%v, err=%v", from, to, a, want, err)
				}
				if err != nil && !errors.Is(err, ErrInvalidTransition) {
					t.Errorf("error must wrap ErrInvalidTransition: %v", err)
				}
			}
		}
	}
}

func TestTransitionErrorDetails(t *testing.T) {
	var te *TransitionError
	err := CheckTransition(StatusSupplierFailed, StatusProcessing, ActorUser)
	if !errors.As(err, &te) || !te.ActorNotAllowed {
		t.Fatalf("user retry must be refused as actor-not-allowed: %v", err)
	}
	err = CheckTransition(StatusPaid, StatusCancelled, ActorAdmin)
	if !errors.As(err, &te) || te.ActorNotAllowed {
		t.Fatalf("cancel after payment must be an unknown edge: %v", err)
	}
	if te.Error() == "" {
		t.Fatal("empty message")
	}
}

func TestCancelOnlyBeforePaid(t *testing.T) {
	for _, s := range AllStatuses {
		ok := CheckTransition(s, StatusCancelled, ActorUser) == nil
		want := s == StatusCreated || s == StatusAwaitingPayment
		if ok != want {
			t.Errorf("cancel from %s: got %v want %v", s, ok, want)
		}
	}
}

func TestTerminalStatuses(t *testing.T) {
	terminal := map[Status]bool{StatusCompleted: true, StatusCancelled: true, StatusPaymentFailed: true, StatusRefunded: true}
	for _, s := range AllStatuses {
		if s.IsTerminal() != terminal[s] {
			t.Errorf("%s terminal=%v", s, s.IsTerminal())
		}
	}
}

func TestParseStatus(t *testing.T) {
	if s, ok := ParseStatus("Paid"); !ok || s != StatusPaid {
		t.Fatal("Paid")
	}
	if _, ok := ParseStatus("paid"); ok {
		t.Fatal("status names are case-sensitive")
	}
}

// TestHappyAndFailurePaths walks the lifecycles of CLAUDE.md §4.
func TestHappyAndFailurePaths(t *testing.T) {
	paths := map[string][]Status{
		"happy":          {StatusCreated, StatusAwaitingPayment, StatusPaid, StatusProcessing, StatusCompleted},
		"payment failed": {StatusCreated, StatusAwaitingPayment, StatusPaymentFailed},
		"refund":         {StatusCreated, StatusAwaitingPayment, StatusPaid, StatusProcessing, StatusSupplierFailed, StatusRefundPending, StatusRefunded},
		"retry":          {StatusProcessing, StatusSupplierFailed, StatusProcessing, StatusCompleted},
		"refused":        {StatusPaid, StatusSupplierFailed, StatusRefundPending, StatusRefunded},
	}
	for name, p := range paths {
		for i := 1; i < len(p); i++ {
			a := ActorSystem
			if p[i-1] == StatusSupplierFailed && p[i] == StatusProcessing {
				a = ActorAdmin
			}
			if err := CheckTransition(p[i-1], p[i], a); err != nil {
				t.Errorf("%s: step %d: %v", name, i, err)
			}
		}
	}
}
