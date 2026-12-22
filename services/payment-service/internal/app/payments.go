package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/siavashbnd/jslmport/services/payment-service/internal/domain"
	"github.com/siavashbnd/jslmport/shared/go/apperr"
	"github.com/siavashbnd/jslmport/shared/go/events"
	"github.com/siavashbnd/jslmport/shared/go/money"
	"github.com/siavashbnd/jslmport/shared/go/reqctx"
)

const Producer = "payment-service"

// Error codes (CLAUDE.md §5).
const (
	CodeUnknownGateway      = "UNKNOWN_GATEWAY"
	CodeGatewayUnavailable  = "PAYMENT_GATEWAY_UNAVAILABLE"
	CodeIntentMismatch      = "PAYMENT_INTENT_MISMATCH"
	CodePaymentClosed       = "PAYMENT_CLOSED"
	CodeNotRefundable       = "PAYMENT_NOT_REFUNDABLE"
	CodeRefundExceeds       = "REFUND_EXCEEDS_PAYMENT"
	CodeInvalidSignature    = "INVALID_CALLBACK_SIGNATURE"
	CodeCallbackIPForbidden = "CALLBACK_IP_NOT_ALLOWED"
	CodeUnknownAuthority    = "UNKNOWN_PAYMENT_SESSION"
	CodeConcurrent          = "CONCURRENT_MODIFICATION"
)

var (
	paymentsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "payments_total", Help: "Closed payments by gateway and result (succeeded, failed, expired).",
	}, []string{"gateway", "result"})
	gatewayCalls = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name: "payment_gateway_request_duration_seconds", Help: "Calls to payment gateways.",
		Buckets: []float64{.05, .1, .25, .5, 1, 2, 4, 8},
	}, []string{"gateway", "operation", "outcome"})
	paymentsHeld = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "payments_held_for_review_total", Help: "Payments the bank reported with a wrong or unconfirmed amount.",
	}, []string{"gateway", "reason"})
	callbacksTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "payment_callbacks_total", Help: "Gateway callbacks by result.",
	}, []string{"gateway", "result"})
	refundsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "payment_refunds_total", Help: "Refunds by gateway and result.",
	}, []string{"gateway", "result"})
)

type Service struct {
	Repo     Repository
	Gateways map[string]Gateway
	// DefaultGateway is used when a request names none.
	DefaultGateway string
	// CallbackBaseURL + "/" + gateway code is where gateways call back.
	CallbackBaseURL string
	// CallbackAllowlist restricts callbacks per gateway to these networks;
	// a gateway without an entry accepts any source (its signature and the
	// server-side verify still apply).
	CallbackAllowlist map[string][]netip.Prefix
	// TTL: how long the user has to pay (default domain.DefaultTTL).
	TTL time.Duration
	// VerifyAfter: open intents untouched for this long are verified by the
	// periodic job (default 15 minutes, CLAUDE.md §2.5).
	VerifyAfter time.Duration
	Log         *slog.Logger
	Now         func() time.Time
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func (s *Service) ttl() time.Duration {
	if s.TTL > 0 {
		return s.TTL
	}
	return domain.DefaultTTL
}

func (s *Service) verifyAfter() time.Duration {
	if s.VerifyAfter > 0 {
		return s.VerifyAfter
	}
	return 15 * time.Minute
}

func (s *Service) gateway(code string) (Gateway, error) {
	if g, ok := s.Gateways[code]; ok {
		return g, nil
	}
	return nil, apperr.BusinessRule(CodeUnknownGateway, "unknown payment gateway").WithDetails(map[string]any{"gateway": code})
}

// ---- create -----------------------------------------------------------------

type CreateInput struct {
	OrderID   uuid.UUID
	UserID    uuid.UUID
	Amount    money.Money
	Gateway   string
	ReturnURL string
}

func (in CreateInput) validate() error {
	bad := map[string]any{}
	if in.OrderID == uuid.Nil {
		bad["order_id"] = "required"
	}
	if in.UserID == uuid.Nil {
		bad["user_id"] = "required"
	}
	if err := in.Amount.Validate(); err != nil || in.Amount.Amount <= 0 {
		bad["amount"] = "must be a positive amount in a supported currency"
	} else if in.Amount.Currency != money.IRR {
		// Licensed Iranian gateways settle in rial only.
		bad["amount"] = "payments are taken in IRR"
	}
	if u, err := url.Parse(in.ReturnURL); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		bad["return_url"] = "must be an absolute http(s) URL"
	}
	if len(bad) > 0 {
		return apperr.Validation("invalid payment intent", bad)
	}
	return nil
}

// CreateIntent opens the payment of an order. It is idempotent per order:
// calling it again returns the same intent (and retries opening the gateway
// session if that failed before). created reports a new intent.
func (s *Service) CreateIntent(ctx context.Context, req CreateInput) (domain.Intent, bool, error) {
	if req.Gateway == "" {
		req.Gateway = s.DefaultGateway
	}
	if err := req.validate(); err != nil {
		return domain.Intent{}, false, err
	}
	gw, err := s.gateway(req.Gateway)
	if err != nil {
		return domain.Intent{}, false, err
	}
	ctx = reqctx.WithOrderID(ctx, req.OrderID.String())

	created := false
	in, err := s.Repo.GetIntentByOrder(ctx, req.OrderID)
	if err != nil {
		return domain.Intent{}, false, err
	}
	if in == nil {
		now := s.now()
		cid := reqctx.CorrelationID(ctx)
		if cid == "" {
			cid = req.OrderID.String()
		}
		n := domain.Intent{
			ID: uuid.New(), OrderID: req.OrderID, UserID: req.UserID, Amount: req.Amount, Gateway: gw.Code(),
			Status: domain.StatusCreated, ReturnURL: req.ReturnURL, CorrelationID: cid, Version: 1,
			ExpiresAt: now.Add(s.ttl()), CreatedAt: now, UpdatedAt: now,
		}
		switch err := s.Repo.CreateIntent(ctx, n); {
		case err == nil:
			in, created = &n, true
			s.Log.InfoContext(ctx, "payment intent created", "payment_id", n.ID, "gateway", n.Gateway,
				"amount", n.Amount.Amount, "currency", n.Amount.Currency)
		case errors.Is(err, ErrDuplicate):
			// A concurrent call for the same order won the race.
			if in, err = s.Repo.GetIntentByOrder(ctx, req.OrderID); err != nil || in == nil {
				return domain.Intent{}, false, fmt.Errorf("intent vanished after duplicate: %w", err)
			}
		default:
			return domain.Intent{}, false, err
		}
	}
	if in.UserID != req.UserID || in.Amount != req.Amount || in.Gateway != gw.Code() {
		return domain.Intent{}, false, apperr.New(http.StatusConflict, CodeIntentMismatch,
			"this order already has a payment with different details")
	}
	if in.Status == domain.StatusCreated {
		if err := s.openSession(ctx, gw, in); err != nil {
			return domain.Intent{}, false, err
		}
	}
	return *in, created, nil
}

// openSession asks the gateway for a payment session and stores the redirect.
func (s *Service) openSession(ctx context.Context, gw Gateway, in *domain.Intent) error {
	if in.Expired(s.now()) {
		return apperr.BusinessRule(CodePaymentClosed, "the time to pay this order is over")
	}
	start := time.Now()
	res, err := gw.CreatePayment(ctx, CreatePaymentReq{
		IntentID: in.ID, Amount: in.Amount, CallbackURL: strings.TrimRight(s.CallbackBaseURL, "/") + "/" + gw.Code(),
		Description: "order " + in.OrderID.String(), ExpiresAt: in.ExpiresAt,
	})
	outcome := "ok"
	if err != nil {
		outcome = "error"
	}
	s.attempt(ctx, gw.Code(), in.ID, "create", outcome, errText(err), time.Since(start))
	if err != nil {
		s.Log.ErrorContext(ctx, "gateway create failed", "payment_id", in.ID, "gateway", gw.Code(), "error", err)
		return apperr.New(http.StatusServiceUnavailable, CodeGatewayUnavailable, "payment gateway is unavailable, try again").Wrap(err)
	}
	prev := in.Version
	if err := in.Redirect(res.Authority, res.RedirectURL, s.now()); err != nil {
		return err
	}
	in.Version = prev + 1
	if err := s.Repo.SaveIntent(ctx, *in, prev, nil); err != nil {
		if errors.Is(err, ErrVersionConflict) {
			// A concurrent call opened its own session first; use that one.
			cur, gerr := s.Repo.GetIntent(ctx, in.ID)
			if gerr != nil || cur == nil {
				return fmt.Errorf("reload intent: %w", gerr)
			}
			*in = *cur
			return nil
		}
		return err
	}
	return nil
}

// ---- read -------------------------------------------------------------------

func (s *Service) Get(ctx context.Context, id uuid.UUID) (domain.Intent, []domain.Refund, error) {
	in, err := s.Repo.GetIntent(ctx, id)
	if err != nil {
		return domain.Intent{}, nil, err
	}
	if in == nil {
		return domain.Intent{}, nil, apperr.NotFound("payment not found")
	}
	refunds, err := s.Repo.Refunds(ctx, id)
	return *in, refunds, err
}

// ---- callback ---------------------------------------------------------------

// HandleCallback stores the gateway's callback as received, then settles the
// payment by verifying it server to server. The callback's own claim
// (OK/NOK) never decides the outcome. A repeated callback has no second
// effect. The returned intent drives only the browser redirect.
func (s *Service) HandleCallback(ctx context.Context, code string, r *http.Request, remoteIP string) (domain.Intent, error) {
	gw, ok := s.Gateways[code]
	if !ok {
		return domain.Intent{}, apperr.NotFound("unknown payment gateway")
	}
	if !s.ipAllowed(code, remoteIP) {
		callbacksTotal.WithLabelValues(code, "ip_forbidden").Inc()
		s.Log.WarnContext(ctx, "callback from a non-allowlisted address", "gateway", code, "remote_ip", remoteIP)
		return domain.Intent{}, apperr.New(http.StatusForbidden, CodeCallbackIPForbidden, "callback source not allowed")
	}
	cb, err := gw.ParseCallback(r)
	if err != nil {
		callbacksTotal.WithLabelValues(code, "malformed").Inc()
		return domain.Intent{}, apperr.Validation("malformed callback", nil).Wrap(err)
	}
	var in *domain.Intent
	if cb.Authority != "" {
		if in, err = s.Repo.GetIntentByAuthority(ctx, code, cb.Authority); err != nil {
			return domain.Intent{}, err
		}
	}
	rec := CallbackRecord{Gateway: code, Authority: cb.Authority, Payload: cb.Raw, SignatureValid: cb.SignatureValid,
		RemoteIP: remoteIP, ReceivedAt: s.now()}
	if in != nil {
		rec.IntentID = &in.ID
		ctx = reqctx.WithCorrelationID(reqctx.WithOrderID(ctx, in.OrderID.String()), in.CorrelationID)
	}
	if err := s.Repo.AddCallback(ctx, rec); err != nil {
		return domain.Intent{}, err
	}
	if !cb.SignatureValid {
		callbacksTotal.WithLabelValues(code, "bad_signature").Inc()
		s.Log.WarnContext(ctx, "callback with an invalid signature", "gateway", code)
		return domain.Intent{}, apperr.New(http.StatusForbidden, CodeInvalidSignature, "invalid callback signature")
	}
	if in == nil {
		callbacksTotal.WithLabelValues(code, "unknown_session").Inc()
		return domain.Intent{}, apperr.Validation("unknown payment session", nil).WithDetails(map[string]any{"code": CodeUnknownAuthority})
	}
	if !in.Status.IsOpen() {
		callbacksTotal.WithLabelValues(code, "duplicate").Inc()
		s.Log.InfoContext(ctx, "repeated callback ignored", "payment_id", in.ID, "status", in.Status)
		return *in, nil
	}
	callbacksTotal.WithLabelValues(code, "accepted").Inc()
	settled, err := s.settle(ctx, gw, *in)
	if err != nil {
		// Outcome unknown for now: the verify job settles it later. The
		// user lands on the result page, which shows "being checked".
		s.Log.ErrorContext(ctx, "verify after callback failed", "payment_id", in.ID, "error", err)
		return *in, nil
	}
	return settled, nil
}

func (s *Service) ipAllowed(gateway, ip string) bool {
	nets := s.CallbackAllowlist[gateway]
	if len(nets) == 0 {
		return true
	}
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return false
	}
	for _, n := range nets {
		if n.Contains(addr.Unmap()) {
			return true
		}
	}
	return false
}

// ---- settle (server-side verification) ---------------------------------------

// settle verifies an open intent with its gateway and closes it when the
// gateway gives a definite answer. An error means the outcome is still
// unknown. Concurrent settles of one intent are safe: the loser re-reads.
func (s *Service) settle(ctx context.Context, gw Gateway, in domain.Intent) (domain.Intent, error) {
	now := s.now()
	if in.Status == domain.StatusCreated {
		// Never redirected, so never payable: close it once its time is up.
		if !in.Expired(now) {
			return in, nil
		}
		return s.close(ctx, in, func(n *domain.Intent) error { return n.Fail(domain.ReasonExpired, "", now) }, false)
	}
	start := time.Now()
	res, err := gw.Verify(ctx, *in.Authority, in.Amount)
	outcome := string(res.Outcome)
	if err != nil {
		outcome = "error"
	}
	s.attempt(ctx, gw.Code(), in.ID, "verify", outcome, firstNonEmpty(errText(err), res.Message), time.Since(start))
	if err != nil {
		return in, err
	}
	switch res.Outcome {
	case VerifyPaid:
		// The paid amount must equal the locked amount exactly; anything else
		// stops the order for a person to look at. It is never "paid".
		if res.PaidAmount == nil || res.PaidAmount.Currency != in.Amount.Currency {
			return s.hold(ctx, in, domain.ReviewAmountNotConfirmed, res, nil)
		}
		if res.PaidAmount.Amount != in.Amount.Amount {
			paid := res.PaidAmount.Amount
			return s.hold(ctx, in, domain.ReviewAmountMismatch, res, &paid)
		}
		return s.close(ctx, in, func(n *domain.Intent) error { return n.Succeed(res.Reference, s.now()) }, true)
	case VerifyNotPaid:
		reason := res.Reason
		if reason == "" {
			reason = domain.ReasonDeclined
		}
		return s.close(ctx, in, func(n *domain.Intent) error { return n.Fail(reason, res.Message, s.now()) }, true)
	case VerifyPending:
		if !in.Expired(now) {
			return in, nil
		}
		return s.close(ctx, in, func(n *domain.Intent) error { return n.Fail(domain.ReasonExpired, res.Message, s.now()) }, true)
	default:
		return in, fmt.Errorf("gateway %s: unknown verify outcome %q", gw.Code(), res.Outcome)
	}
}

// hold parks the payment for review, with an error-level log and a metric
// that pages (PaymentHeldForReview alert).
func (s *Service) hold(ctx context.Context, in domain.Intent, reason domain.ReviewReason, res VerifyRes, paid *int64) (domain.Intent, error) {
	out, err := s.close(ctx, in, func(n *domain.Intent) error {
		return n.Hold(reason, res.Reference, paid, res.Message, s.now())
	}, true)
	if err != nil {
		return out, err
	}
	if out.Status == domain.StatusNeedsReview {
		paymentsHeld.WithLabelValues(in.Gateway, string(reason)).Inc()
		attrs := []any{"payment_id", in.ID, "order_id", in.OrderID, "reason", reason, "expected", in.Amount.Amount}
		if paid != nil {
			attrs = append(attrs, "reported_paid", *paid)
		}
		s.Log.ErrorContext(ctx, "payment held for review: the bank's amount does not match the locked price", attrs...)
	}
	return out, nil
}

// close applies change to the intent and saves it with its event (when
// emit) in one transaction. If someone else closed it first, the stored
// intent is returned unchanged.
func (s *Service) close(ctx context.Context, in domain.Intent, change func(*domain.Intent) error, emit bool) (domain.Intent, error) {
	prev := in.Version
	if err := change(&in); err != nil {
		return in, err
	}
	in.Version = prev + 1
	var evs []Event
	if emit {
		ev, err := s.outcomeEvent(ctx, in)
		if err != nil {
			return in, err
		}
		evs = []Event{ev}
	}
	if err := s.Repo.SaveIntent(ctx, in, prev, evs); err != nil {
		if errors.Is(err, ErrReferenceReused) && in.Status == domain.StatusSucceeded {
			// The gateway answered "paid" with a receipt that already paid for
			// another order: hold this one for a person instead.
			s.Log.ErrorContext(ctx, "bank reference reused across payments", "payment_id", in.ID)
			orig := in
			orig.Status, orig.Version, orig.GatewayReference, orig.VerifiedAt = domain.StatusRedirected, prev, nil, nil
			return s.close(ctx, orig, func(n *domain.Intent) error {
				return n.Hold(domain.ReviewReferenceReused, "", nil, "gateway reference already used by another payment", s.now())
			}, true)
		}
		if errors.Is(err, ErrVersionConflict) {
			cur, gerr := s.Repo.GetIntent(ctx, in.ID)
			if gerr != nil || cur == nil {
				return in, fmt.Errorf("reload intent: %w", gerr)
			}
			return *cur, nil
		}
		return in, err
	}
	paymentsTotal.WithLabelValues(in.Gateway, string(in.Status)).Inc()
	attrs := []any{"payment_id", in.ID, "status", in.Status, "gateway", in.Gateway}
	if in.FailureReason != nil {
		attrs = append(attrs, "reason", *in.FailureReason)
	}
	s.Log.InfoContext(ctx, "payment closed", attrs...)
	return in, nil
}

func (s *Service) outcomeEvent(ctx context.Context, in domain.Intent) (Event, error) {
	switch in.Status {
	case domain.StatusSucceeded:
		return s.event(ctx, in, "PaymentSucceeded", map[string]any{
			"payment_id": in.ID, "order_id": in.OrderID, "user_id": in.UserID, "amount": in.Amount,
			"gateway": in.Gateway, "gateway_reference": *in.GatewayReference, "verified_at": in.VerifiedAt.UTC(),
		})
	case domain.StatusFailed, domain.StatusExpired:
		p := map[string]any{
			"payment_id": in.ID, "order_id": in.OrderID, "user_id": in.UserID, "amount": in.Amount,
			"gateway": in.Gateway, "reason": *in.FailureReason,
		}
		if in.GatewayMessage != nil {
			p["gateway_message"] = *in.GatewayMessage
		}
		return s.event(ctx, in, "PaymentFailed", p)
	case domain.StatusNeedsReview:
		// Never "paid": order-service only holds the order for people.
		var paid *money.Money
		if in.PaidAmount != nil {
			paid = &money.Money{Amount: *in.PaidAmount, Currency: in.Amount.Currency}
		}
		return s.event(ctx, in, "PaymentHeldForReview", map[string]any{
			"payment_id": in.ID, "order_id": in.OrderID, "user_id": in.UserID, "amount": in.Amount,
			"gateway": in.Gateway, "review_reason": *in.ReviewReason, "paid_amount": paid,
		})
	}
	return Event{}, fmt.Errorf("no outcome event for status %s", in.Status)
}

// event builds an envelope with the intent's correlation id (the order's),
// so the whole order shares one correlation_id across services.
func (s *Service) event(ctx context.Context, in domain.Intent, typ string, payload any) (Event, error) {
	ctx = reqctx.WithCorrelationID(ctx, in.CorrelationID)
	env, err := events.New(ctx, Producer, typ, 1, in.ID.String(), payload)
	if err != nil {
		return Event{}, err
	}
	return Event{RoutingKey: events.RoutingKey("payment", typ), Envelope: env}, nil
}

// ---- verify job -----------------------------------------------------------------

// VerifyPending settles open intents nobody heard back about: the callback
// never arrived (user closed the browser) or its verify failed. It returns
// how many it closed.
func (s *Service) VerifyPending(ctx context.Context) (int, error) {
	now := s.now()
	list, err := s.Repo.OpenIntents(ctx, now.Add(-s.verifyAfter()), now, 100)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, in := range list {
		gw, ok := s.Gateways[in.Gateway]
		if !ok {
			s.Log.ErrorContext(ctx, "open intent of an unconfigured gateway", "payment_id", in.ID, "gateway", in.Gateway)
			continue
		}
		ictx := reqctx.WithCorrelationID(reqctx.WithOrderID(ctx, in.OrderID.String()), in.CorrelationID)
		out, err := s.settle(ictx, gw, in)
		if err != nil {
			s.Log.ErrorContext(ictx, "verify job: verify failed", "payment_id", in.ID, "error", err)
			continue
		}
		if !out.Status.IsOpen() {
			n++
			s.Log.InfoContext(ictx, "verify job settled a payment", "payment_id", in.ID, "status", out.Status)
		}
	}
	return n, nil
}

// RunVerifier runs VerifyPending every interval until ctx ends.
func (s *Service) RunVerifier(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		if _, err := s.VerifyPending(ctx); err != nil && ctx.Err() == nil {
			s.Log.ErrorContext(ctx, "verify job failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// ---- refunds -----------------------------------------------------------------

type RefundInput struct {
	RefundRef string
	Amount    money.Money
	Reason    string
}

// Refund returns (part of) a verified payment. It is idempotent on
// RefundRef: a repeated call returns the stored refund, and retries the
// gateway if the earlier attempt's outcome was unknown.
func (s *Service) Refund(ctx context.Context, paymentID uuid.UUID, req RefundInput) (domain.Refund, error) {
	if strings.TrimSpace(req.Reason) == "" || req.RefundRef == "" || req.Amount.Validate() != nil || req.Amount.Amount <= 0 {
		return domain.Refund{}, apperr.Validation("invalid refund", map[string]any{"amount": "positive", "reason": "required"})
	}
	in, err := s.Repo.GetIntent(ctx, paymentID)
	if err != nil {
		return domain.Refund{}, err
	}
	if in == nil {
		return domain.Refund{}, apperr.NotFound("payment not found")
	}
	ctx = reqctx.WithCorrelationID(reqctx.WithOrderID(ctx, in.OrderID.String()), in.CorrelationID)
	gw, err := s.gateway(in.Gateway)
	if err != nil {
		return domain.Refund{}, err
	}
	if !in.Status.IsPaid() {
		return domain.Refund{}, apperr.BusinessRule(CodeNotRefundable, "only a verified payment can be refunded").
			WithDetails(map[string]any{"status": in.Status})
	}
	if req.Amount.Currency != in.Amount.Currency {
		return domain.Refund{}, apperr.Validation("refund currency must match the payment", nil)
	}
	r, isNew, err := s.Repo.CreateRefund(ctx, domain.Refund{
		ID: uuid.New(), PaymentID: in.ID, RefundRef: req.RefundRef, Amount: req.Amount, Reason: req.Reason,
		Status: domain.RefundPending, CreatedAt: s.now(),
	})
	if err != nil {
		return domain.Refund{}, err
	}
	if r.PaymentID != in.ID || r.Amount != req.Amount {
		return domain.Refund{}, apperr.New(http.StatusConflict, apperr.CodeIdempotencyMismatch,
			"refund reference was already used for another refund")
	}
	if r.Status != domain.RefundPending {
		return r, nil
	}
	if isNew && req.Amount.Amount > in.Refundable() {
		_ = s.Repo.FailRefund(ctx, failRefund(r, "exceeds refundable amount"))
		return domain.Refund{}, apperr.BusinessRule(CodeRefundExceeds, "refund is larger than what is left of the payment").
			WithDetails(map[string]any{"refundable": in.Refundable()})
	}
	return s.sendRefund(ctx, gw, *in, r)
}

func (s *Service) sendRefund(ctx context.Context, gw Gateway, in domain.Intent, r domain.Refund) (domain.Refund, error) {
	start := time.Now()
	res, err := gw.Refund(ctx, RefundReq{Authority: deref(in.Authority), Reference: deref(in.GatewayReference), Amount: r.Amount, RefundRef: r.RefundRef})
	outcome := map[bool]string{true: "done", false: "refused"}[res.Done]
	if err != nil {
		outcome = "error"
	}
	s.attempt(ctx, gw.Code(), in.ID, "refund", outcome, firstNonEmpty(errText(err), res.Message), time.Since(start))
	if err != nil {
		// Outcome unknown: the refund stays pending and the caller retries
		// with the same reference (the gateway refund is idempotent on it).
		refundsTotal.WithLabelValues(gw.Code(), "error").Inc()
		s.Log.ErrorContext(ctx, "gateway refund failed", "payment_id", in.ID, "refund_id", r.ID, "error", err)
		return r, apperr.New(http.StatusServiceUnavailable, CodeGatewayUnavailable,
			"refund is pending: the gateway did not answer, retry with the same Idempotency-Key").Wrap(err)
	}
	if !res.Done {
		r = failRefund(r, firstNonEmpty(res.Message, "refused by gateway"))
		refundsTotal.WithLabelValues(gw.Code(), "refused").Inc()
		return r, s.Repo.FailRefund(ctx, r)
	}
	for range 3 {
		now := s.now()
		prev := in.Version
		if err := in.ApplyRefund(r.Amount.Amount, now); err != nil {
			return r, apperr.BusinessRule(CodeRefundExceeds, err.Error())
		}
		in.Version = prev + 1
		done := r
		done.Status, done.CompletedAt = domain.RefundCompleted, &now
		if res.Reference != "" {
			done.GatewayReference = &res.Reference
		}
		p := map[string]any{
			"refund_id": done.ID, "refund_ref": done.RefundRef, "payment_id": in.ID, "order_id": in.OrderID,
			"user_id": in.UserID, "amount": done.Amount, "completed_at": now,
		}
		if res.Reference != "" {
			p["gateway_reference"] = res.Reference
		}
		ev, err := s.event(ctx, in, "RefundCompleted", p)
		if err != nil {
			return r, err
		}
		err = s.Repo.CompleteRefund(ctx, done, in, prev, []Event{ev})
		if errors.Is(err, ErrVersionConflict) {
			cur, gerr := s.Repo.GetIntent(ctx, in.ID)
			if gerr != nil || cur == nil {
				return r, fmt.Errorf("reload intent: %w", gerr)
			}
			in = *cur
			continue
		}
		if err != nil {
			return r, err
		}
		refundsTotal.WithLabelValues(gw.Code(), "completed").Inc()
		s.Log.InfoContext(ctx, "refund completed", "payment_id", in.ID, "refund_id", done.ID, "amount", done.Amount.Amount)
		return done, nil
	}
	return r, apperr.New(http.StatusConflict, CodeConcurrent, "payment changed concurrently, try again")
}

func failRefund(r domain.Refund, why string) domain.Refund {
	r.Status, r.FailureReason = domain.RefundFailed, &why
	return r
}

// ---- helpers --------------------------------------------------------------------

func (s *Service) attempt(ctx context.Context, gateway string, id uuid.UUID, op, outcome, msg string, d time.Duration) {
	gatewayCalls.WithLabelValues(gateway, op, outcome).Observe(d.Seconds())
	if err := s.Repo.AddAttempt(ctx, Attempt{IntentID: id, Operation: op, Outcome: outcome, Message: msg, Latency: d, CreatedAt: s.now()}); err != nil {
		s.Log.ErrorContext(ctx, "record gateway attempt failed", "error", err)
	}
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
