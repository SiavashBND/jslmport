package app

// Nightly three-way reconciliation (ADR-0013). Each night:
//
//   - payment-service compares its payments with the bank (read-only inquiry);
//   - provider-engine compares its top-ups with each supplier;
//   - order-service (here) compares every order with its payment and its
//     supplier order, so the three records — bank, orders, supplier — are
//     tied together end to end.
//
// Every difference is stored append-only, counted in a metric and alerted.

import (
	"context"
	"errors"
	"time"

	"github.com/siavashbnd/jslmport/shared/go/nightly"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/siavashbnd/jslmport/services/order-service/internal/domain"
	"github.com/siavashbnd/jslmport/shared/go/apperr"
)

type RecoRun struct {
	ID         int64      `json:"id"`
	WindowFrom time.Time  `json:"window_from"`
	WindowTo   time.Time  `json:"window_to"`
	Trigger    string     `json:"trigger"`
	StartedBy  *string    `json:"started_by"`
	Status     string     `json:"status"`
	Checked    int        `json:"checked"`
	Mismatches int        `json:"mismatches"`
	Error      *string    `json:"error"`
	StartedAt  time.Time  `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at"`
}

type Mismatch struct {
	RunID           int64          `json:"run_id"`
	OrderID         *uuid.UUID     `json:"order_id"`
	PaymentID       *uuid.UUID     `json:"payment_id"`
	SupplierOrderID *uuid.UUID     `json:"supplier_order_id"`
	Kind            string         `json:"kind"`
	Severity        string         `json:"severity"` // critical | warning
	Order           map[string]any `json:"order"`
	Payment         map[string]any `json:"payment"`
	Supplier        map[string]any `json:"supplier"`
	CreatedAt       time.Time      `json:"created_at"`
}

// Mismatch kinds. Critical ones may mean money or a top-up was given
// without its counterpart.
const (
	KindToppedUpAndRefunded     = "topped_up_and_refunded"
	KindToppedUpWithoutPayment  = "topped_up_without_payment"
	KindPaidNotDelivered        = "paid_not_delivered"
	KindCompletedWithoutTopup   = "completed_without_topup"
	KindCompletedWithoutPayment = "completed_without_payment"
	KindRefundNotAtBank         = "refund_not_at_bank"
	KindAmountDiffers           = "amount_differs"
	KindPaymentOfAnotherUser    = "payment_of_another_user"
	KindPaymentWithoutOrder     = "payment_without_order"
	KindTopupWithoutOrder       = "topup_without_order"
	KindStatusDiffers           = "status_differs"
	KindHeldForReview           = "held_for_review"
	KindWaitingOnPerson         = "waiting_on_person"
	KindStuck                   = "stuck"
)

var critical = map[string]bool{
	KindToppedUpAndRefunded: true, KindToppedUpWithoutPayment: true, KindPaidNotDelivered: true,
	KindCompletedWithoutTopup: true, KindCompletedWithoutPayment: true, KindRefundNotAtBank: true,
	KindAmountDiffers: true, KindPaymentOfAnotherUser: true, KindPaymentWithoutOrder: true, KindTopupWithoutOrder: true,
}

var (
	recoMismatches = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "order_reconciliation_mismatches_total",
		Help: "Three-way reconciliation differences between orders, payments and top-ups, by kind and severity.",
	}, []string{"kind", "severity"})
	recoLastRun = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "order_reconciliation_last_run_timestamp_seconds",
		Help: "When the last three-way reconciliation finished.",
	})
)

// ErrRunExists: the scheduled run for this window already exists.
var ErrRunExists = errors.New("reconciliation run already exists")

const (
	maxRecoWindow = 31 * 24 * time.Hour
	// Payments and top-ups of an order can be created after the order's own
	// day (late payment, admin retry): they are read up to this long after.
	recoLookAhead = 72 * time.Hour
	// An order still waiting after this long is reported.
	recoStaleAfter = 24 * time.Hour
)

// Reconcile compares every order created in [from, to) with its payment and
// its supplier order.
func (s *Service) Reconcile(ctx context.Context, from, to time.Time, trigger, by string) (RecoRun, error) {
	if !from.Before(to) || to.Sub(from) > maxRecoWindow {
		return RecoRun{}, apperr.Validation("invalid window", map[string]any{"to": "must be after from, at most 31 days"})
	}
	run := RecoRun{WindowFrom: from, WindowTo: to, Trigger: trigger, Status: "running", StartedAt: s.now()}
	if by != "" {
		run.StartedBy = &by
	}
	run, err := s.Repo.StartRun(ctx, run)
	if err != nil {
		return RecoRun{}, err
	}
	err = s.reconcile(ctx, &run)
	now := s.now()
	run.FinishedAt, run.Status = &now, "completed"
	if err != nil {
		msg := err.Error()
		run.Status, run.Error = "failed", &msg
	}
	if ferr := s.Repo.FinishRun(ctx, run); ferr != nil {
		return run, errors.Join(err, ferr)
	}
	if err == nil {
		recoLastRun.Set(float64(now.Unix()))
	}
	return run, err
}

func (s *Service) reconcile(ctx context.Context, run *RecoRun) error {
	until := run.WindowTo.Add(recoLookAhead)
	if n := s.now(); until.After(n) {
		until = n.Add(time.Minute)
	}
	if !until.After(run.WindowFrom) {
		until = run.WindowTo
	}
	payments := map[uuid.UUID]PaymentRecord{}
	for cursor := ""; ; {
		page, next, err := s.PaymentList.ListPayments(ctx, run.WindowFrom, until, cursor)
		if err != nil {
			return err
		}
		for _, p := range page {
			payments[p.OrderID] = p
		}
		if next == "" {
			break
		}
		cursor = next
	}
	supplier := map[uuid.UUID]SupplierOrder{}
	for cursor := ""; ; {
		page, next, err := s.Providers.List(ctx, run.WindowFrom, until, cursor)
		if err != nil {
			return err
		}
		for _, so := range page {
			supplier[so.OrderID] = so
		}
		if next == "" {
			break
		}
		cursor = next
	}

	seen := map[uuid.UUID]bool{}
	var after *Cursor
	for {
		page, err := s.Repo.ListWindow(ctx, run.WindowFrom, run.WindowTo, after, 200)
		if err != nil {
			return err
		}
		for _, o := range page {
			run.Checked++
			seen[o.ID] = true
			var pay *PaymentRecord
			if p, ok := payments[o.ID]; ok {
				pay = &p
			}
			var sup *SupplierOrder
			if x, ok := supplier[o.ID]; ok {
				sup = &x
			}
			for _, kind := range s.compareOrder(o, pay, sup) {
				if err := s.addMismatch(ctx, run, kind, &o, pay, sup); err != nil {
					return err
				}
			}
		}
		if len(page) < 200 {
			break
		}
		last := page[len(page)-1]
		after = &Cursor{CreatedAt: last.CreatedAt, ID: last.ID}
	}

	// Payments and top-ups that no order of this window explains. Only
	// those whose order is unknown here are looked up.
	for oid, p := range payments {
		if seen[oid] {
			continue
		}
		o, err := s.Repo.Get(ctx, oid)
		if err != nil {
			return err
		}
		if o == nil {
			p := p
			if err := s.addMismatch(ctx, run, KindPaymentWithoutOrder, nil, &p, nil); err != nil {
				return err
			}
		}
	}
	for oid, so := range supplier {
		if seen[oid] {
			continue
		}
		o, err := s.Repo.Get(ctx, oid)
		if err != nil {
			return err
		}
		if o == nil {
			so := so
			if err := s.addMismatch(ctx, run, KindTopupWithoutOrder, nil, nil, &so); err != nil {
				return err
			}
		}
	}
	return nil
}

func paidStatus(st string) bool {
	return st == "succeeded" || st == "partially_refunded" || st == "refunded"
}

// compareOrder lists what is wrong with one order against its payment and
// its supplier order.
func (s *Service) compareOrder(o domain.Order, pay *PaymentRecord, sup *SupplierOrder) []string {
	var out []string
	add := func(k string) { out = append(out, k) }
	supOK := sup != nil && sup.Status == "succeeded"
	payPaid := pay != nil && paidStatus(pay.Status)
	refunded := pay != nil && pay.RefundedAmount.Amount > 0

	if o.HeldReason != nil {
		add(KindHeldForReview)
	}
	if pay != nil && pay.UserID != o.UserID {
		add(KindPaymentOfAnotherUser)
	}
	if payPaid && pay.Amount != o.PayAmount && o.HeldReason == nil {
		add(KindAmountDiffers)
	}
	switch {
	case supOK && refunded:
		add(KindToppedUpAndRefunded)
	case supOK && !payPaid:
		add(KindToppedUpWithoutPayment)
	}
	switch o.Status {
	case domain.StatusCompleted:
		if !supOK {
			add(KindCompletedWithoutTopup)
		}
		if !payPaid {
			add(KindCompletedWithoutPayment) // refunded after delivery is topped_up_and_refunded
		}
	case domain.StatusCreated, domain.StatusAwaitingPayment, domain.StatusCancelled, domain.StatusPaymentFailed:
		if pay != nil && pay.Status == "succeeded" && o.HeldReason == nil {
			add(KindPaidNotDelivered)
		}
	case domain.StatusRefunded:
		if pay == nil || pay.Status != "refunded" {
			add(KindRefundNotAtBank)
		}
	case domain.StatusSupplierFailed, domain.StatusRefundPending:
		if sup != nil && sup.Status == "succeeded" {
			add(KindStatusDiffers)
		} else if s.now().Sub(o.UpdatedAt) > recoStaleAfter {
			add(KindWaitingOnPerson)
		}
	case domain.StatusPaid, domain.StatusProcessing:
		if sup != nil && (sup.Status == "succeeded" || sup.Status == "failed") {
			add(KindStatusDiffers)
		} else if s.now().Sub(o.UpdatedAt) > recoStaleAfter {
			add(KindStuck)
		}
	}
	return out
}

func (s *Service) addMismatch(ctx context.Context, run *RecoRun, kind string, o *domain.Order, pay *PaymentRecord, sup *SupplierOrder) error {
	sev := "warning"
	if critical[kind] {
		sev = "critical"
	}
	m := Mismatch{RunID: run.ID, Kind: kind, Severity: sev, Order: map[string]any{}, Payment: map[string]any{},
		Supplier: map[string]any{}, CreatedAt: s.now()}
	if o != nil {
		id := o.ID
		m.OrderID = &id
		m.Order = map[string]any{"status": o.Status, "pay_amount": o.PayAmount, "held_reason": o.HeldReason,
			"supplier_review": o.SupplierReview, "updated_at": o.UpdatedAt}
	}
	if pay != nil {
		id := pay.ID
		m.PaymentID = &id
		if m.OrderID == nil {
			oid := pay.OrderID
			m.OrderID = &oid
		}
		m.Payment = map[string]any{"status": pay.Status, "amount": pay.Amount, "refunded": pay.RefundedAmount}
	}
	if sup != nil {
		id := sup.ID
		m.SupplierOrderID = &id
		if m.OrderID == nil {
			oid := sup.OrderID
			m.OrderID = &oid
		}
		m.Supplier = map[string]any{"status": sup.Status, "face_value": sup.FaceValue, "provider_code": sup.ProviderCode}
	}
	run.Mismatches++
	recoMismatches.WithLabelValues(kind, sev).Inc()
	s.Log.ErrorContext(ctx, "three-way reconciliation mismatch", "kind", kind, "severity", sev, "order_id", m.OrderID,
		"payment_id", m.PaymentID, "supplier_order_id", m.SupplierOrderID)
	return s.Repo.AddMismatch(ctx, m)
}

// RunNightly reconciles the previous UTC day once a day from hour:00 UTC,
// and catches up nights missed while the service was down (up to
// nightly.CatchUpDays). The unique scheduled-run index makes it safe on
// many replicas.
func (s *Service) RunNightly(ctx context.Context, hour int) {
	if r, err := s.Repo.LastCompletedRun(ctx); err == nil && r != nil && r.FinishedAt != nil {
		recoLastRun.Set(float64(r.FinishedAt.Unix()))
	}
	nightly.Run(ctx, s.now, hour, func(ctx context.Context, from, to time.Time) bool {
		run, err := s.Reconcile(ctx, from, to, "schedule", "")
		switch {
		case errors.Is(err, ErrRunExists):
			return true // already run (another replica, or before a restart)
		case err != nil:
			s.Log.ErrorContext(ctx, "nightly three-way reconciliation failed", "from", from, "error", err)
			return false // tried again next minute
		}
		s.Log.InfoContext(ctx, "nightly three-way reconciliation finished", "from", from, "run_id", run.ID,
			"checked", run.Checked, "mismatches", run.Mismatches)
		return true
	})
}

func (s *Service) Runs(ctx context.Context, limit int) ([]RecoRun, error) {
	return s.Repo.Runs(ctx, limit)
}

func (s *Service) RunMismatches(ctx context.Context, id int64) ([]Mismatch, error) {
	return s.Repo.Mismatches(ctx, id)
}
