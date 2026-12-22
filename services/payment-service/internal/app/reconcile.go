package app

import (
	"context"
	"errors"
	"time"

	"github.com/siavashbnd/jslmport/shared/go/nightly"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/siavashbnd/jslmport/services/payment-service/internal/domain"
	"github.com/siavashbnd/jslmport/shared/go/apperr"
	"github.com/siavashbnd/jslmport/shared/go/money"
)

// Nightly reconciliation of our payments against the bank: every payment
// created in the window is looked up at the bank with a read-only inquiry
// and compared. Each difference is stored (append-only) and alerted.

// Mismatch kinds, most serious first.
const (
	// The bank took the money but we recorded no payment: the buyer paid and
	// got nothing.
	KindPaidAtBankNotRecorded = "paid_at_bank_not_recorded"
	// We recorded a payment the bank does not hold: we may have delivered
	// without being paid.
	KindNotPaidAtBank   = "not_paid_at_bank"
	KindAmountDiffers   = "amount_differs"
	KindRefundDiffers   = "refund_differs"
	KindRefundPending   = "refund_pending"
	KindHeldForReview   = "held_for_review"
	KindStillOpen       = "still_open"
	KindMissingAtBank   = "missing_at_bank"
	KindBankUnreachable = "bank_unreachable"
)

var (
	recoMismatches = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "payment_reconciliation_mismatches_total",
		Help: "Differences between our payments and the bank, by kind.",
	}, []string{"kind"})
	recoLastRun = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "payment_reconciliation_last_run_timestamp_seconds",
		Help: "When the last bank reconciliation finished.",
	})
)

// ErrRunExists: the scheduled run for this window has already started.
var ErrRunExists = errors.New("reconciliation run already exists")

// MaxRecoWindow bounds one run.
const MaxRecoWindow = 31 * 24 * time.Hour

// ReconcileBank compares every payment created in [from, to) with the bank.
func (s *Service) ReconcileBank(ctx context.Context, from, to time.Time, trigger, by string) (RecoRun, error) {
	if !from.Before(to) || to.Sub(from) > MaxRecoWindow {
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
	var after *Cursor
	for {
		page, err := s.Repo.ListIntents(ctx, run.WindowFrom, run.WindowTo, after, 200)
		if err != nil {
			return err
		}
		for _, in := range page {
			run.Checked++
			for _, m := range s.compareWithBank(ctx, in) {
				m.RunID, m.CreatedAt = run.ID, s.now()
				pid, oid := in.ID, in.OrderID
				m.PaymentID, m.OrderID = &pid, &oid
				run.Mismatches++
				recoMismatches.WithLabelValues(m.Kind).Inc()
				s.Log.ErrorContext(ctx, "bank reconciliation mismatch", "payment_id", in.ID, "order_id", in.OrderID,
					"kind", m.Kind, "ours", m.Ours, "bank", m.Bank)
				if err := s.Repo.AddMismatch(ctx, m); err != nil {
					return err
				}
			}
		}
		if len(page) < 200 {
			return nil
		}
		last := page[len(page)-1]
		after = &Cursor{CreatedAt: last.CreatedAt, ID: last.ID}
	}
}

func (s *Service) compareWithBank(ctx context.Context, in domain.Intent) []Mismatch {
	ours := map[string]any{"status": in.Status, "amount": in.Amount, "refunded": in.RefundedAmount}
	if in.GatewayReference != nil {
		ours["reference"] = *in.GatewayReference
	}
	var out []Mismatch
	add := func(kind string, bank map[string]any, details map[string]any) {
		if details == nil {
			details = map[string]any{}
		}
		if bank == nil {
			bank = map[string]any{}
		}
		out = append(out, Mismatch{Kind: kind, Ours: ours, Bank: bank, Details: details})
	}

	// Pending refunds older than a day need a person whatever the bank says.
	if refunds, err := s.Repo.Refunds(ctx, in.ID); err == nil {
		for _, r := range refunds {
			if r.Status == domain.RefundPending && s.now().Sub(r.CreatedAt) > 24*time.Hour {
				add(KindRefundPending, nil, map[string]any{"refund_id": r.ID, "refund_ref": r.RefundRef, "since": r.CreatedAt})
			}
		}
	}

	if in.Authority == nil {
		// The bank session was never opened: nothing can be held there.
		if in.Status == domain.StatusCreated && s.now().Sub(in.CreatedAt) > 24*time.Hour {
			add(KindStillOpen, nil, nil)
		}
		return out
	}
	gw, err := s.gateway(in.Gateway)
	if err != nil {
		add(KindBankUnreachable, nil, map[string]any{"error": "gateway not configured"})
		return out
	}
	res, err := gw.Inquire(ctx, *in.Authority)
	if err != nil {
		add(KindBankUnreachable, nil, map[string]any{"error": errText(err)})
		return out
	}
	bank := map[string]any{"status": res.Status, "refunded": res.Refunded}
	if res.Status == BankPaid {
		bank["amount"] = res.Amount
	}
	if res.Reference != "" {
		bank["reference"] = res.Reference
	}

	switch {
	case in.Status == domain.StatusNeedsReview:
		add(KindHeldForReview, bank, map[string]any{"review_reason": in.ReviewReason})
	case in.Status.IsPaid():
		switch {
		case res.Status == BankUnknown:
			add(KindMissingAtBank, bank, nil)
		case res.Status != BankPaid:
			add(KindNotPaidAtBank, bank, nil)
		case res.Amount != money.Money{Amount: in.Captured(), Currency: in.Amount.Currency}:
			add(KindAmountDiffers, bank, nil)
		case res.Refunded != in.RefundedAmount:
			add(KindRefundDiffers, bank, nil)
		}
	case in.Status == domain.StatusFailed || in.Status == domain.StatusExpired:
		if res.Status == BankPaid && res.Refunded < res.Amount.Amount {
			add(KindPaidAtBankNotRecorded, bank, nil)
		}
	default: // created / redirected: still open on our side
		if res.Status == BankPaid {
			add(KindPaidAtBankNotRecorded, bank, nil)
		} else if s.now().Sub(in.CreatedAt) > 24*time.Hour {
			add(KindStillOpen, bank, nil)
		}
	}
	return out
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
		run, err := s.ReconcileBank(ctx, from, to, "schedule", "")
		switch {
		case errors.Is(err, ErrRunExists):
			return true // already run (another replica, or before a restart)
		case err != nil:
			s.Log.ErrorContext(ctx, "nightly bank reconciliation failed", "from", from, "error", err)
			return false // tried again next minute
		}
		s.Log.InfoContext(ctx, "nightly bank reconciliation finished", "from", from, "run_id", run.ID,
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

// ListPayments pages payments created in [from, to) (order-service's
// three-way reconciliation).
func (s *Service) ListPayments(ctx context.Context, from, to time.Time, after *Cursor, limit int) ([]domain.Intent, *Cursor, error) {
	if !from.Before(to) || to.Sub(from) > MaxRecoWindow {
		return nil, nil, apperr.Validation("invalid window", map[string]any{"to": "must be after from, at most 31 days"})
	}
	if limit <= 0 || limit > 500 {
		limit = 500
	}
	items, err := s.Repo.ListIntents(ctx, from, to, after, limit+1)
	if err != nil {
		return nil, nil, err
	}
	var next *Cursor
	if len(items) > limit {
		items = items[:limit]
		last := items[limit-1]
		next = &Cursor{CreatedAt: last.CreatedAt, ID: last.ID}
	}
	return items, next, nil
}
