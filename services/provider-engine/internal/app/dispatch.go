package app

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/sony/gobreaker/v2"

	"github.com/siavashbnd/jslmport/services/provider-engine/internal/domain"
	"github.com/siavashbnd/jslmport/shared/go/mask"
	"github.com/siavashbnd/jslmport/shared/go/reqctx"
)

// Dispatch sends pending requests. Each one is first marked "sent" and
// committed (ClaimPending), only then is the supplier called: if this
// process dies in between, the request is resolved by asking the supplier
// for its status, never by sending it again.
func (s *Service) Dispatch(ctx context.Context, limit int) (int, error) {
	s.init()
	reqs, err := s.Repo.ClaimPending(ctx, s.now(), limit)
	if err != nil {
		return 0, err
	}
	for _, r := range reqs {
		if err := s.send(ctx, r); err != nil {
			s.Log.ErrorContext(ctx, "dispatch failed", "request_ref", r.RequestRef, "error", err)
		}
	}
	return len(reqs), nil
}

func (s *Service) send(ctx context.Context, r domain.Request) error {
	o, err := s.Repo.GetOrder(ctx, r.SupplierOrderID)
	if err != nil || o == nil {
		return fmt.Errorf("load supplier order: %w", err)
	}
	ctx = reqctx.WithOrderID(reqctx.WithCorrelationID(ctx, o.CorrelationID), o.OrderID.String())
	p := s.Providers[r.ProviderCode]
	if p == nil {
		// The supplier was removed from configuration after the request was
		// accepted: nothing was sent.
		return s.notSent(ctx, *o, r, domain.SupplierError{Code: domain.ErrOperatorUnavailable, Retryable: true, Message: "supplier not configured"})
	}
	if err := s.limiters[r.ProviderCode].Wait(ctx); err != nil {
		// Shutting down before the call: the request stays "sent" and the
		// poller learns from the supplier that it never arrived.
		return err
	}
	start := time.Now()
	cctx, cancel := context.WithTimeout(ctx, s.cfg.CallTimeout)
	res, err := s.breakers[r.ProviderCode].Execute(func() (domain.Result, error) {
		return p.CreateOrder(cctx, TopupRequest{Ref: r.RequestRef, SKU: r.ProviderSKU, MSISDN: o.RecipientMSISDN, FaceValue: o.FaceValue})
	})
	cancel()
	took := time.Since(start)
	latency.WithLabelValues(r.ProviderCode, "create").Observe(took.Seconds())
	ms := int(took.Milliseconds())
	r.LatencyMS = &ms

	switch {
	case errors.Is(err, gobreaker.ErrOpenState), errors.Is(err, gobreaker.ErrTooManyRequests), errors.Is(err, ErrNotSent):
		return s.notSent(ctx, *o, r, domain.SupplierError{Code: domain.ErrOperatorUnavailable, Retryable: true, Message: "supplier unavailable, request not sent"})
	case err != nil:
		// Timeout or broken connection after sending: the top-up may have
		// happened. Never send again; ask for the status until it is final.
		s.Log.WarnContext(ctx, "supplier did not answer, outcome unknown", "request_ref", r.RequestRef,
			"provider", r.ProviderCode, "error", err)
		return s.apply(ctx, *o, r, nil, err)
	}
	return s.apply(ctx, *o, r, &res, nil)
}

func (s *Service) notSent(ctx context.Context, o domain.Order, r domain.Request, e domain.SupplierError) error {
	prev := r.Version
	if err := r.FailNotSent(e, s.now()); err != nil {
		return err
	}
	r.Version = prev + 1
	requestsTotal.WithLabelValues(r.ProviderCode, "not_sent").Inc()
	return s.save(ctx, o, r, prev)
}

// poll asks the supplier for the status of an open request.
func (s *Service) poll(ctx context.Context, r domain.Request) error {
	s.init()
	o, err := s.Repo.GetOrder(ctx, r.SupplierOrderID)
	if err != nil || o == nil {
		return fmt.Errorf("load supplier order: %w", err)
	}
	ctx = reqctx.WithOrderID(reqctx.WithCorrelationID(ctx, o.CorrelationID), o.OrderID.String())
	p := s.Providers[r.ProviderCode]
	if p == nil {
		return s.reschedule(ctx, *o, r, errors.New("supplier not configured"))
	}
	if err := s.limiters[r.ProviderCode].Wait(ctx); err != nil {
		return err
	}
	start := time.Now()
	cctx, cancel := context.WithTimeout(ctx, s.cfg.CallTimeout)
	res, err := p.GetOrderStatus(cctx, r.RequestRef)
	cancel()
	latency.WithLabelValues(r.ProviderCode, "status").Observe(time.Since(start).Seconds())
	if err != nil {
		return s.reschedule(ctx, *o, r, err)
	}
	return s.apply(ctx, *o, r, &res, nil)
}

// reschedule records a failed status query: the request stays open.
func (s *Service) reschedule(ctx context.Context, o domain.Order, r domain.Request, cause error) error {
	s.Log.WarnContext(ctx, "supplier status query failed", "request_ref", r.RequestRef, "error", cause)
	return s.apply(ctx, o, r, nil, cause)
}

// apply records what the supplier said (res) or that it could not be
// reached (callErr), and the order's status and event when it is final.
func (s *Service) apply(ctx context.Context, o domain.Order, r domain.Request, res *domain.Result, callErr error) error {
	now := s.now()
	prev := r.Version
	if res == nil {
		if r.Status == domain.RequestSent {
			if err := r.MarkUnknown(now); err != nil {
				return err
			}
		} else {
			r.UpdatedAt = now
		}
		if res == nil && callErr != nil {
			r.Error = &domain.SupplierError{Code: domain.ErrTimeout, Retryable: true, Message: "no answer from the supplier"}
		}
	} else {
		if res.Raw != nil {
			res.Raw = redact(res.Raw)
		}
		if err := r.Apply(*res, o.FaceValue, s.cfg.NotFound, now); err != nil {
			return err
		}
	}
	if r.Status.Open() {
		r.Polls++
		next := now.Add(domain.NextPoll(r.Polls - 1))
		if r.Polls == 1 && res == nil {
			next = now.Add(s.cfg.FirstPollAfter)
		}
		r.NextPollAt = &next
		if r.EscalatedAt == nil && r.SentAt != nil && now.Sub(*r.SentAt) >= s.cfg.EscalateAfter {
			r.EscalatedAt = &now
			escalatedTotal.WithLabelValues(r.ProviderCode).Inc()
			s.Log.ErrorContext(ctx, "top-up outcome still unknown: escalated to operations (no re-send, no refund)",
				"request_ref", r.RequestRef, "provider", r.ProviderCode, "since", r.SentAt)
		}
	}
	r.Version = prev + 1
	requestsTotal.WithLabelValues(r.ProviderCode, string(r.Status)).Inc()
	if r.Status == domain.RequestNeedsReview {
		reviewTotal.WithLabelValues(r.ProviderCode).Inc()
		s.Log.ErrorContext(ctx, "supplier reported a top-up that differs from the order: held for review",
			"request_ref", r.RequestRef, "provider", r.ProviderCode, "ordered", o.FaceValue.Amount, "delivered", r.DeliveredAmount)
	}
	return s.save(ctx, o, r, prev)
}

// save stores the request and, when the order's status follows from it,
// the order and its event, in one transaction.
func (s *Service) save(ctx context.Context, o domain.Order, r domain.Request, prev int) error {
	status := domain.OrderStatusOf(r.Status)
	if status == o.Status && (r.ProviderReference == nil || o.ProviderReference != nil) {
		return s.Repo.SaveRequest(ctx, r, prev, nil, 0, nil)
	}
	prevOrder := o.Version
	o.Status, o.Version, o.UpdatedAt = status, prevOrder+1, r.UpdatedAt
	o.ProviderCode = &r.ProviderCode
	if r.ProviderReference != nil {
		o.ProviderReference = r.ProviderReference
	}
	o.Error = nil
	if status == domain.OrderFailed || status == domain.OrderNeedsReview {
		o.Error = r.Error
	}
	var evs []Event
	switch status {
	case domain.OrderSucceeded:
		ref := r.RequestRef
		if r.ProviderReference != nil {
			ref = *r.ProviderReference
		}
		ev, err := s.event(ctx, o, "SupplierOrderSucceeded", map[string]any{
			"supplier_order_id": o.ID, "order_id": o.OrderID, "provider_code": r.ProviderCode,
			"provider_reference": ref, "face_value": o.FaceValue, "completed_at": r.UpdatedAt,
		})
		if err != nil {
			return err
		}
		evs = append(evs, ev)
		s.Log.InfoContext(ctx, "top-up succeeded", "request_ref", r.RequestRef, "provider", r.ProviderCode,
			"msisdn", mask.Phone(o.RecipientMSISDN))
	case domain.OrderUnknown, domain.OrderNeedsReview:
		// The order is under review: no re-send and no refund until the
		// answer is final. order-service shows it and tells the buyer.
		p := map[string]any{
			"supplier_order_id": o.ID, "order_id": o.OrderID, "provider_code": r.ProviderCode,
			"reason": string(status), "since": r.UpdatedAt,
		}
		if r.Error != nil {
			p["error"] = *r.Error
		}
		ev, err := s.event(ctx, o, "SupplierOrderUnderReview", p)
		if err != nil {
			return err
		}
		evs = append(evs, ev)
	case domain.OrderFailed:
		reqs, err := s.Repo.Requests(ctx, o.ID)
		if err != nil {
			return err
		}
		tried := []string{}
		for _, q := range reqs {
			if q.ID != r.ID {
				tried = append(tried, q.ProviderCode)
			}
		}
		tried = append(tried, r.ProviderCode)
		e := domain.SupplierError{Code: domain.ErrUnknown}
		if r.Error != nil {
			e = *r.Error
		}
		ev, err := s.event(ctx, o, "SupplierOrderFailed", map[string]any{
			"supplier_order_id": o.ID, "order_id": o.OrderID, "error": e,
			"providers_tried": tried, "attempts": r.Attempt,
		})
		if err != nil {
			return err
		}
		evs = append(evs, ev)
		s.Log.WarnContext(ctx, "top-up failed definitively", "request_ref", r.RequestRef, "provider", r.ProviderCode,
			"code", e.Code, "not_sent", r.NotSent)
	}
	err := s.Repo.SaveRequest(ctx, r, prev, &o, prevOrder, evs)
	if errors.Is(err, ErrVersionConflict) {
		// Another worker resolved it first (poller vs callback): its result stands.
		s.Log.InfoContext(ctx, "request changed concurrently, keeping the other result", "request_ref", r.RequestRef)
		return nil
	}
	return err
}

// redact drops sensitive values from a supplier response before it is stored.
func redact(m map[string]any) map[string]any {
	out := mask.Map(m)
	for k, v := range out {
		if s, ok := v.(string); ok && msisdnLike(s) {
			out[k] = mask.Phone(s)
		}
	}
	return out
}

func msisdnLike(s string) bool {
	if len(s) < 10 || len(s) > 16 || s[0] != '+' {
		return false
	}
	for _, c := range s[1:] {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// PollDue queries the supplier for open requests that are due.
func (s *Service) PollDue(ctx context.Context, limit int) (int, error) {
	s.init()
	reqs, err := s.Repo.DuePolls(ctx, s.now(), limit)
	if err != nil {
		return 0, err
	}
	for _, r := range reqs {
		if err := s.poll(ctx, r); err != nil {
			s.Log.ErrorContext(ctx, "status poll failed", "request_ref", r.RequestRef, "error", err)
		}
	}
	return len(reqs), nil
}

// RunWorkers sends pending requests and polls open ones until ctx ends.
func (s *Service) RunWorkers(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		if _, err := s.Dispatch(ctx, 20); err != nil && ctx.Err() == nil {
			s.Log.Error("dispatcher", "error", err)
		}
		if _, err := s.PollDue(ctx, 50); err != nil && ctx.Err() == nil {
			s.Log.Error("poller", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
