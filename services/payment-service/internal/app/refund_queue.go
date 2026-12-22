package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/siavashbnd/jslmport/services/payment-service/internal/domain"
	"github.com/siavashbnd/jslmport/shared/go/money"
	"github.com/siavashbnd/jslmport/shared/go/reqctx"
)

// Refunds requested by order-service (RefundRequested) are recorded first,
// inside the event's transaction, and sent to the bank afterwards by the
// refund worker. The bank call never happens inside a database transaction,
// and the refund reference makes every resend idempotent at the bank.

var (
	refundRequestsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "payment_refund_requests_total",
		Help: "Refund requests received from order-service, by result (queued, duplicate, rejected).",
	}, []string{"result"})
	refundOldestPending = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "payment_refund_oldest_pending_seconds",
		Help: "Age of the oldest refund not yet confirmed by the bank (0 when none).",
	})
)

// RefundRequest is the payload of RefundRequested.
type RefundRequest struct {
	RefundRef string      `json:"refund_ref"`
	OrderID   uuid.UUID   `json:"order_id"`
	PaymentID uuid.UUID   `json:"payment_id"`
	UserID    uuid.UUID   `json:"user_id"`
	Amount    money.Money `json:"amount"`
	Reason    string      `json:"reason"`
	Actor     string      `json:"actor"`
}

// ErrRefundRejected marks a request that can never be honoured (it names a
// payment of another order or user, or asks for more than was paid). The
// consumer sends it to the DLQ; operations are alerted.
var ErrRefundRejected = errors.New("refund request rejected")

// QueueRefund checks a refund request against the payment and queues it.
// It is idempotent on RefundRef: the same request again changes nothing.
func (s *Service) QueueRefund(ctx context.Context, req RefundRequest) (domain.Refund, error) {
	reject := func(why string, details map[string]any) (domain.Refund, error) {
		refundRequestsTotal.WithLabelValues("rejected").Inc()
		s.Log.ErrorContext(ctx, "refund request rejected", append([]any{"why", why, "refund_ref", req.RefundRef,
			"payment_id", req.PaymentID, "order_id", req.OrderID}, flatten(details)...)...)
		return domain.Refund{}, fmt.Errorf("%w: %s", ErrRefundRejected, why)
	}
	if strings.TrimSpace(req.RefundRef) == "" || strings.TrimSpace(req.Reason) == "" ||
		req.Amount.Validate() != nil || req.Amount.Amount <= 0 {
		return reject("malformed request", nil)
	}
	in, err := s.Repo.GetIntent(ctx, req.PaymentID)
	if err != nil {
		return domain.Refund{}, err
	}
	if in == nil {
		return reject("unknown payment", nil)
	}
	ctx = reqctx.WithCorrelationID(reqctx.WithOrderID(ctx, in.OrderID.String()), in.CorrelationID)
	// The money goes back only to the payment of the same order and user.
	if in.OrderID != req.OrderID || in.UserID != req.UserID {
		return reject("payment belongs to another order or user", nil)
	}
	if req.Amount.Currency != in.Amount.Currency {
		return reject("currency differs from the payment", map[string]any{"payment_currency": in.Amount.Currency})
	}
	now := s.now()
	r, isNew, err := s.Repo.CreateRefund(ctx, domain.Refund{
		ID: uuid.New(), PaymentID: in.ID, RefundRef: req.RefundRef, Amount: req.Amount, Reason: req.Reason,
		Status: domain.RefundPending, CreatedAt: now, RequestedBy: "order_event", NextAttemptAt: &now,
	})
	if err != nil {
		return domain.Refund{}, err
	}
	if !isNew {
		if r.PaymentID != in.ID || r.Amount != req.Amount {
			return reject("refund reference reused for another refund", nil)
		}
		refundRequestsTotal.WithLabelValues("duplicate").Inc()
		return r, nil
	}
	// Checked after recording, so the refused request stays on file as a
	// failed refund (and is alerted) instead of disappearing into the DLQ.
	// A payment held for review (the bank captured another amount) is
	// refundable up to what the bank captured; order-service asks for that
	// only after two people approved.
	if in.Refundable() <= 0 || req.Amount.Amount > in.Refundable() {
		why := "payment is not refundable"
		if in.Refundable() > 0 {
			why = "exceeds refundable amount"
		}
		r = failRefund(r, why)
		if err := s.Repo.FailRefund(ctx, r); err != nil {
			return domain.Refund{}, err
		}
		refundRequestsTotal.WithLabelValues("rejected").Inc()
		refundsTotal.WithLabelValues(in.Gateway, "refused").Inc()
		s.Log.ErrorContext(ctx, "refund request refused", "why", why, "refund_ref", r.RefundRef,
			"status", in.Status, "refundable", in.Refundable(), "asked", req.Amount.Amount)
		return r, nil
	}
	refundRequestsTotal.WithLabelValues("queued").Inc()
	s.Log.InfoContext(ctx, "refund queued", "refund_id", r.ID, "refund_ref", r.RefundRef, "amount", r.Amount.Amount)
	return r, nil
}

// SendDueRefunds sends queued refunds to the bank. A refund whose outcome
// is unknown stays pending and is tried again later with the same
// reference; a refused one is marked failed (and alerted).
func (s *Service) SendDueRefunds(ctx context.Context, limit int) (int, error) {
	due, err := s.Repo.DueRefunds(ctx, s.now(), limit)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, r := range due {
		in, err := s.Repo.GetIntent(ctx, r.PaymentID)
		if err != nil || in == nil {
			s.Log.ErrorContext(ctx, "refund worker: payment unreadable", "refund_id", r.ID, "error", err)
			continue
		}
		rctx := reqctx.WithCorrelationID(reqctx.WithOrderID(ctx, in.OrderID.String()), in.CorrelationID)
		gw, err := s.gateway(in.Gateway)
		if err != nil {
			s.Log.ErrorContext(rctx, "refund worker: gateway not configured", "refund_id", r.ID, "gateway", in.Gateway)
			continue
		}
		done, err := s.sendRefund(rctx, gw, *in, r)
		if err != nil {
			attempts := r.Attempts + 1
			next := s.now().Add(refundBackoff(attempts))
			if derr := s.Repo.DeferRefund(ctx, r.ID, attempts, next, errText(err)); derr != nil {
				s.Log.ErrorContext(rctx, "refund worker: defer failed", "refund_id", r.ID, "error", derr)
			}
			continue
		}
		if done.Status == domain.RefundFailed {
			s.Log.ErrorContext(rctx, "bank refused the refund: needs a person", "refund_id", r.ID,
				"reason", deref(done.FailureReason))
		}
		n++
	}
	return n, nil
}

// refundBackoff: 1m, 2m, 4m … capped at 1h.
func refundBackoff(attempts int) time.Duration {
	d := time.Minute << min(attempts-1, 6)
	return min(d, time.Hour)
}

// RunRefunds sends due refunds every interval until ctx ends.
func (s *Service) RunRefunds(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		if _, err := s.SendDueRefunds(ctx, 50); err != nil && ctx.Err() == nil {
			s.Log.ErrorContext(ctx, "refund worker failed", "error", err)
		}
		if oldest, err := s.Repo.OldestPendingRefund(ctx); err == nil {
			age := 0.0
			if oldest != nil {
				age = s.now().Sub(*oldest).Seconds()
			}
			refundOldestPending.Set(age)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func flatten(m map[string]any) []any {
	out := make([]any, 0, 2*len(m))
	for k, v := range m {
		out = append(out, k, v)
	}
	return out
}
