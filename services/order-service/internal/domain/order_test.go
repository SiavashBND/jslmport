package domain

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestApplyRecordsHistory(t *testing.T) {
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	o := &Order{ID: uuid.New(), Status: StatusCreated}
	h, err := o.Apply(Change{To: StatusCancelled, Actor: ActorUser, ActorID: "u1", Reason: "changed mind"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if o.Status != StatusCancelled || !o.UpdatedAt.Equal(now) {
		t.Fatalf("order not updated: %+v", o)
	}
	if *h.From != StatusCreated || h.To != StatusCancelled || *h.Reason != "changed mind" || *h.ActorID != "u1" || h.OrderID != o.ID {
		t.Fatalf("history: %+v", h)
	}
	if _, err := o.Apply(Change{To: StatusPaid, Actor: ActorSystem}, now); !errors.Is(err, ErrInvalidTransition) {
		t.Fatal("cancelled order must not move")
	}
	if o.Status != StatusCancelled {
		t.Fatal("refused change must not alter the order")
	}
	pay := &Order{Status: StatusCreated}
	h, _ = pay.Apply(Change{To: StatusAwaitingPayment, Actor: ActorSystem}, now)
	if h.Reason != nil || h.ActorID != nil {
		t.Fatal("empty reason and actor id must be stored as null")
	}
	if pay.PaymentID != nil {
		t.Fatal("payment id set without one in the change")
	}
	pid := uuid.New()
	linked := &Order{Status: StatusCreated}
	if _, err := linked.Apply(Change{To: StatusAwaitingPayment, Actor: ActorSystem, PaymentID: &pid}, now); err != nil {
		t.Fatal(err)
	}
	pid = uuid.Nil // the order keeps its own copy
	if linked.PaymentID == nil || *linked.PaymentID == uuid.Nil {
		t.Fatalf("payment id not linked: %v", linked.PaymentID)
	}
}

func TestValidateRecipient(t *testing.T) {
	for in, ok := range map[string]bool{
		"+93791234567": true, "+93701234567": true,
		"+989121234567": false, "0791234567": false, "+9379123456": false, "+937912345678": false, "+93591234567": false,
	} {
		if (ValidateRecipient(in) == nil) != ok {
			t.Errorf("%s: want ok=%v", in, ok)
		}
	}
}

func TestOrderIDIsDeterministic(t *testing.T) {
	u := uuid.New()
	a, b := OrderID(u, "k1"), OrderID(u, "k1")
	if a != b {
		t.Fatal("same user and key must give the same id")
	}
	if OrderID(u, "k1") == OrderID(u, "k2") || OrderID(u, "k1") == OrderID(uuid.New(), "k1") {
		t.Fatal("different user or key must give different ids")
	}
}

func TestFormatOrderNo(t *testing.T) {
	if got := FormatOrderNo(time.Date(2026, 12, 8, 23, 0, 0, 0, time.UTC), 123); got != "ORD-20261208-000123" {
		t.Fatal(got)
	}
	if got := FormatOrderNo(time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC), 12345678); got != "ORD-20261208-12345678" {
		t.Fatal(got)
	}
}

func TestOrderRefAndSearch(t *testing.T) {
	for in, want := range map[string]string{
		"ORD-20261219-000123": "123", "ORD-20261219-1234567": "1234567", "ORD-20261219-000000": "ORD-20261219-000000", "x": "x",
	} {
		if got := OrderRef(in); got != want {
			t.Errorf("ref %q: %q", in, got)
		}
	}
	for _, tc := range []struct{ in, exact, suffix string }{
		{"ORD-20261219-000123", "ORD-20261219-000123", ""},
		{" ord-20261219-000123 ", "ORD-20261219-000123", ""},
		{"123", "", "-000123"}, {"#123", "", "-000123"}, {"000123", "", "-000123"}, {"1234567", "", "-1234567"},
	} {
		e, s, ok := OrderSearch(tc.in)
		if !ok || e != tc.exact || s != tc.suffix {
			t.Errorf("%q: %q %q %v", tc.in, e, s, ok)
		}
	}
	for _, bad := range []string{"", "0", "#", "abc", "ORD-2026-1", "12345678901234", "1 2"} {
		if _, _, ok := OrderSearch(bad); ok {
			t.Errorf("%q accepted", bad)
		}
	}
}
