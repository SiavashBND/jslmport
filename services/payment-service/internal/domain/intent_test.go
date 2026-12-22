package domain

import (
	"errors"
	"testing"
	"time"

	"github.com/siavashbnd/jslmport/shared/go/money"
)

var t0 = time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)

func intent(s Status) *Intent {
	return &Intent{Status: s, Amount: money.Money{Amount: 785000, Currency: "IRR"}, ExpiresAt: t0.Add(DefaultTTL)}
}

func TestCanTransition(t *testing.T) {
	all := []Status{StatusCreated, StatusRedirected, StatusSucceeded, StatusFailed, StatusExpired, StatusPartiallyRefunded, StatusRefunded}
	allowed := map[[2]Status]bool{
		{StatusCreated, StatusRedirected}:                  true,
		{StatusCreated, StatusExpired}:                     true,
		{StatusRedirected, StatusSucceeded}:                true,
		{StatusRedirected, StatusFailed}:                   true,
		{StatusRedirected, StatusExpired}:                  true,
		{StatusSucceeded, StatusPartiallyRefunded}:         true,
		{StatusSucceeded, StatusRefunded}:                  true,
		{StatusPartiallyRefunded, StatusPartiallyRefunded}: true,
		{StatusPartiallyRefunded, StatusRefunded}:          true,
	}
	for _, from := range all {
		for _, to := range all {
			if got := CanTransition(from, to); got != allowed[[2]Status{from, to}] {
				t.Errorf("%s -> %s: got %v", from, to, got)
			}
		}
	}
}

func TestStatusPredicates(t *testing.T) {
	tests := []struct {
		s          Status
		open, paid bool
	}{
		{StatusCreated, true, false},
		{StatusRedirected, true, false},
		{StatusSucceeded, false, true},
		{StatusPartiallyRefunded, false, true},
		{StatusRefunded, false, true},
		{StatusFailed, false, false},
		{StatusExpired, false, false},
	}
	for _, tt := range tests {
		if tt.s.IsOpen() != tt.open || tt.s.IsPaid() != tt.paid {
			t.Errorf("%s: open=%v paid=%v", tt.s, tt.s.IsOpen(), tt.s.IsPaid())
		}
	}
}

func TestRedirectSucceed(t *testing.T) {
	in := intent(StatusCreated)
	if err := in.Redirect("", "https://x", t0); err == nil {
		t.Fatal("empty authority accepted")
	}
	if err := in.Redirect("A1", "https://gw/A1", t0); err != nil {
		t.Fatal(err)
	}
	if in.Status != StatusRedirected || *in.Authority != "A1" || *in.RedirectURL != "https://gw/A1" {
		t.Fatalf("%+v", in)
	}
	if err := in.Redirect("A2", "https://gw/A2", t0); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("second redirect: %v", err)
	}
	if err := in.Succeed("", t0); err == nil {
		t.Fatal("empty reference accepted")
	}
	at := t0.Add(time.Minute)
	if err := in.Succeed("REF1", at); err != nil {
		t.Fatal(err)
	}
	if in.Status != StatusSucceeded || *in.GatewayReference != "REF1" || !in.VerifiedAt.Equal(at) || !in.UpdatedAt.Equal(at) {
		t.Fatalf("%+v", in)
	}
	if err := in.Fail(ReasonDeclined, "", at); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("fail after success: %v", err)
	}
}

func TestFail(t *testing.T) {
	tests := []struct {
		from   Status
		reason FailureReason
		want   Status
		ok     bool
	}{
		{StatusRedirected, ReasonDeclined, StatusFailed, true},
		{StatusRedirected, ReasonCancelledByUser, StatusFailed, true},
		{StatusRedirected, ReasonExpired, StatusExpired, true},
		{StatusCreated, ReasonExpired, StatusExpired, true},
		{StatusCreated, ReasonDeclined, StatusCreated, false},
		{StatusSucceeded, ReasonExpired, StatusSucceeded, false},
	}
	for _, tt := range tests {
		in := intent(tt.from)
		err := in.Fail(tt.reason, "bank says no", t0)
		if (err == nil) != tt.ok || in.Status != tt.want {
			t.Errorf("%s/%s: err=%v status=%s", tt.from, tt.reason, err, in.Status)
			continue
		}
		if tt.ok && (*in.FailureReason != tt.reason || *in.GatewayMessage != "bank says no") {
			t.Errorf("%s/%s: %+v", tt.from, tt.reason, in)
		}
	}
	in := intent(StatusRedirected)
	_ = in.Fail(ReasonDeclined, "", t0)
	if in.GatewayMessage != nil {
		t.Error("empty message stored")
	}
}

func TestRefunds(t *testing.T) {
	in := intent(StatusRedirected)
	if in.Refundable() != 0 {
		t.Fatal("unpaid intent is refundable")
	}
	if err := in.ApplyRefund(1, t0); err == nil {
		t.Fatal("refund of unpaid intent accepted")
	}
	in.Status = StatusSucceeded
	for _, bad := range []int64{0, -5, 785001} {
		if err := in.ApplyRefund(bad, t0); err == nil {
			t.Errorf("refund %d accepted", bad)
		}
	}
	if err := in.ApplyRefund(185000, t0); err != nil || in.Status != StatusPartiallyRefunded || in.Refundable() != 600000 {
		t.Fatalf("partial: %v %+v", err, in)
	}
	if err := in.ApplyRefund(100000, t0); err != nil || in.Status != StatusPartiallyRefunded {
		t.Fatalf("second partial: %v", err)
	}
	if err := in.ApplyRefund(500000, t0); err != nil || in.Status != StatusRefunded || in.Refundable() != 0 {
		t.Fatalf("final: %v %+v", err, in)
	}
	if err := in.ApplyRefund(1, t0); err == nil {
		t.Fatal("refund beyond the amount accepted")
	}
}

func TestExpired(t *testing.T) {
	in := intent(StatusRedirected)
	if in.Expired(t0) || in.Expired(t0.Add(DefaultTTL-time.Second)) {
		t.Error("expired too early")
	}
	if !in.Expired(t0.Add(DefaultTTL)) {
		t.Error("not expired at ExpiresAt")
	}
}

func TestHoldForReview(t *testing.T) {
	now := time.Now()
	in := Intent{Status: StatusRedirected, Amount: money.Money{Amount: 1000, Currency: "IRR"}}
	paid := int64(900)
	if err := in.Hold(ReviewAmountMismatch, "REF", &paid, "differs", now); err != nil {
		t.Fatal(err)
	}
	if in.Status != StatusNeedsReview || *in.ReviewReason != ReviewAmountMismatch || *in.PaidAmount != 900 || *in.GatewayReference != "REF" {
		t.Fatalf("%+v", in)
	}
	// Neither open nor paid; refundable only up to what the bank captured
	// (the refund itself is approved by two people at order-service).
	if in.Status.IsOpen() || in.Status.IsPaid() || in.Captured() != 900 || in.Refundable() != 900 {
		t.Fatalf("held payment: captured %d refundable %d", in.Captured(), in.Refundable())
	}
	if err := in.ApplyRefund(901, now); err == nil {
		t.Fatal("refund above the captured amount")
	}
	unknown := Intent{Status: StatusRedirected, Amount: money.Money{Amount: 1000, Currency: "IRR"}}
	_ = unknown.Hold(ReviewAmountNotConfirmed, "REF", nil, "", now)
	if unknown.Refundable() != 0 || unknown.ApplyRefund(1, now) == nil {
		t.Fatal("a held payment with an unconfirmed amount must not be refundable")
	}
	if err := in.Hold(ReviewAmountMismatch, "", nil, "", now); err == nil {
		t.Fatal("hold twice")
	}
	for _, from := range []Status{StatusCreated, StatusSucceeded, StatusFailed, StatusExpired} {
		x := Intent{Status: from}
		if err := x.Hold(ReviewAmountNotConfirmed, "", nil, "", now); err == nil {
			t.Fatalf("hold from %s", from)
		}
	}
	if !CanTransition(StatusNeedsReview, StatusSucceeded) || !CanTransition(StatusNeedsReview, StatusFailed) ||
		!CanTransition(StatusNeedsReview, StatusRefunded) || CanTransition(StatusRefunded, StatusNeedsReview) {
		t.Fatal("review resolution transitions")
	}
	// Refunding exactly the captured amount closes it as refunded, and the
	// locked amount no longer matters.
	if err := in.ApplyRefund(900, now); err != nil || in.Status != StatusRefunded || in.Refundable() != 0 || in.Captured() != 900 {
		t.Fatalf("full refund of a held payment: %v %+v", err, in)
	}
}
