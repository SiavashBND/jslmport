package domain

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/siavashbnd/jslmport/shared/go/money"
)

var (
	t0   = time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	face = money.Money{Amount: 10000, Currency: "AFN"}
)

func sent() Request {
	r := Request{ID: uuid.New(), Status: RequestPending, Version: 1}
	if err := r.MarkSent(t0); err != nil {
		panic(err)
	}
	return r
}

func TestCanStartRequest(t *testing.T) {
	failed := Request{Status: RequestFailed}
	cases := []struct {
		name   string
		prev   []Request
		manual bool
		want   error
	}{
		{"first request is automatic", nil, false, nil},
		{"first request manual is fine", nil, true, nil},
		{"never automatic after a failure", []Request{failed}, false, ErrAutomaticRetry},
		{"manual after a definitive failure", []Request{failed}, true, nil},
		{"not while pending", []Request{{Status: RequestPending}}, true, ErrLiveRequest},
		{"not while sent", []Request{{Status: RequestSent}}, true, ErrLiveRequest},
		{"not while processing", []Request{{Status: RequestProcessing}}, true, ErrLiveRequest},
		{"not while unknown", []Request{{Status: RequestUnknown}}, true, ErrLiveRequest},
		{"not while under review", []Request{{Status: RequestNeedsReview}}, true, ErrLiveRequest},
		{"never after a success", []Request{failed, {Status: RequestSucceeded}}, true, ErrLiveRequest},
		{"attempt cap", []Request{failed, failed, failed, failed, failed}, true, ErrTooManyAttempts},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := CanStartRequest(c.prev, c.manual); !errors.Is(got, c.want) {
				t.Fatalf("got %v, want %v", got, c.want)
			}
		})
	}
}

func TestTransitions(t *testing.T) {
	final := []RequestStatus{RequestSucceeded, RequestFailed, RequestNeedsReview}
	for _, f := range final {
		for _, to := range []RequestStatus{RequestPending, RequestSent, RequestProcessing, RequestUnknown, RequestSucceeded, RequestFailed, RequestNeedsReview} {
			if CanMove(f, to) {
				t.Errorf("final status %s may move to %s", f, to)
			}
		}
	}
	if CanMove(RequestPending, RequestSucceeded) {
		t.Error("a request that was never sent cannot succeed")
	}
	if !CanMove(RequestUnknown, RequestSucceeded) || !CanMove(RequestSent, RequestUnknown) {
		t.Error("expected transitions missing")
	}
}

func TestMarkSentOnlyOnce(t *testing.T) {
	r := sent()
	if r.SentAt == nil || !r.SentAt.Equal(t0) || r.Status != RequestSent {
		t.Fatalf("%+v", r)
	}
	if err := r.MarkSent(t0); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("second send allowed: %v", err)
	}
}

func TestFailNotSent(t *testing.T) {
	r := sent()
	if err := r.FailNotSent(SupplierError{Code: ErrOperatorUnavailable, Retryable: true}, t0); err != nil {
		t.Fatal(err)
	}
	if !r.NotSent || r.Status != RequestFailed || r.CompletedAt == nil {
		t.Fatalf("%+v", r)
	}
	u := sent()
	_ = u.MarkUnknown(t0)
	if err := u.FailNotSent(SupplierError{Code: ErrUnknown}, t0); err == nil {
		t.Fatal("a request with an unknown outcome was declared never sent")
	}
}

func TestApply(t *testing.T) {
	half := money.Money{Amount: 5000, Currency: "AFN"}
	other := money.Money{Amount: 10000, Currency: "USD"}
	rule := NotFoundRule{Times: 3, Within: 10 * time.Minute}
	cases := []struct {
		name string
		res  Result
		want RequestStatus
	}{
		{"exact success", Result{State: ResultSucceeded, Delivered: &face, Reference: "X1"}, RequestSucceeded},
		{"other amount is reviewed", Result{State: ResultSucceeded, Delivered: &half}, RequestNeedsReview},
		{"other currency is reviewed", Result{State: ResultSucceeded, Delivered: &other}, RequestNeedsReview},
		{"success without amount is reviewed", Result{State: ResultSucceeded}, RequestNeedsReview},
		{"failure", Result{State: ResultFailed, Error: &SupplierError{Code: ErrInvalidMSISDN}}, RequestFailed},
		{"failure without error", Result{State: ResultFailed}, RequestFailed},
		{"processing", Result{State: ResultProcessing}, RequestProcessing},
		{"one not-found is not final", Result{State: ResultNotFound}, RequestUnknown},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := sent()
			if err := r.Apply(c.res, face, rule, t0.Add(time.Second)); err != nil {
				t.Fatal(err)
			}
			if r.Status != c.want {
				t.Fatalf("status %s, want %s", r.Status, c.want)
			}
			if c.want == RequestFailed && r.Error == nil {
				t.Fatal("failure without error")
			}
		})
	}
	r := sent()
	if err := r.Apply(Result{State: "bogus"}, face, rule, t0); err == nil {
		t.Fatal("unknown state accepted")
	}
}

func TestNotFoundNeedsTimesAndTime(t *testing.T) {
	rule := NotFoundRule{Times: 3, Within: 10 * time.Minute}
	r := sent()
	// Three answers within a minute are not enough: the supplier may index late.
	for i := range 3 {
		if err := r.Apply(Result{State: ResultNotFound}, face, rule, t0.Add(time.Duration(i+1)*20*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	if r.Status != RequestUnknown {
		t.Fatalf("declared failed after %d quick answers", r.NotFoundCount)
	}
	if err := r.Apply(Result{State: ResultNotFound}, face, rule, t0.Add(11*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if r.Status != RequestFailed || r.Error == nil || !r.Error.Retryable {
		t.Fatalf("%+v", r)
	}
	// Found later after all: a definitive status always wins over not-found counts.
	q := sent()
	_ = q.Apply(Result{State: ResultNotFound}, face, rule, t0.Add(time.Minute))
	_ = q.Apply(Result{State: ResultSucceeded, Delivered: &face}, face, rule, t0.Add(2*time.Minute))
	if q.Status != RequestSucceeded {
		t.Fatal(q.Status)
	}
}

func TestFinalCannotChange(t *testing.T) {
	r := sent()
	_ = r.Apply(Result{State: ResultFailed}, face, DefaultNotFoundRule, t0)
	if err := r.Apply(Result{State: ResultSucceeded, Delivered: &face}, face, DefaultNotFoundRule, t0); err == nil {
		t.Fatal("a failed request turned into a success")
	}
}

func TestStatusHelpers(t *testing.T) {
	m := map[RequestStatus]OrderStatus{
		RequestPending: OrderAccepted, RequestSent: OrderProcessing, RequestProcessing: OrderProcessing,
		RequestUnknown: OrderUnknown, RequestNeedsReview: OrderNeedsReview, RequestSucceeded: OrderSucceeded,
		RequestFailed: OrderFailed,
	}
	for rs, os := range m {
		if OrderStatusOf(rs) != os {
			t.Errorf("%s -> %s", rs, OrderStatusOf(rs))
		}
	}
	if RequestFailed.Live() || !RequestNeedsReview.Live() || RequestSucceeded.Open() || !RequestUnknown.Open() {
		t.Error("Live/Open wrong")
	}
	id := uuid.MustParse("6f1c2a52-6c39-4c39-9d8b-8f1a3e2c1b00")
	if RequestRef(id, 2) != "TP-6f1c2a52-6c39-4c39-9d8b-8f1a3e2c1b00-2" {
		t.Error(RequestRef(id, 2))
	}
}

func TestNextPoll(t *testing.T) {
	if NextPoll(0) != 10*time.Second || NextPoll(1) != 20*time.Second || NextPoll(30) != 10*time.Minute {
		t.Fatal(NextPoll(0), NextPoll(1), NextPoll(30))
	}
}
