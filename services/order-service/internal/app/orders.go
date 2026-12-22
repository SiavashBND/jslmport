package app

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/siavashbnd/jslmport/services/order-service/internal/domain"
	"github.com/siavashbnd/jslmport/shared/go/apperr"
	"github.com/siavashbnd/jslmport/shared/go/events"
	"github.com/siavashbnd/jslmport/shared/go/reqctx"
)

const Producer = "order-service"

// Error codes (CLAUDE.md §5). Pricing's quote codes pass through unchanged.
const (
	CodeQuoteNotFound          = "QUOTE_NOT_FOUND"
	CodeQuoteExpired           = "QUOTE_EXPIRED"
	CodeQuoteConsumed          = "QUOTE_ALREADY_CONSUMED"
	CodeOperatorNotDetected    = "OPERATOR_NOT_DETECTED"
	CodeMSISDNOperatorMismatch = "MSISDN_OPERATOR_MISMATCH"
	CodeNoPayment              = "PAYMENT_NOT_FOUND"
	CodeConcurrentModification = "CONCURRENT_MODIFICATION"
	CodePricingUnavailable     = "PRICING_UNAVAILABLE"
	CodeCatalogUnavailable     = "CATALOG_UNAVAILABLE"
	CodePaymentUnavailable     = "PAYMENT_UNAVAILABLE"
	CodePaymentClosed          = "PAYMENT_CLOSED"
)

var (
	ordersTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "orders_total", Help: "Order status changes by resulting status.",
	}, []string{"status"})
	createTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "order_create_requests_total", Help: "Order create requests by result.",
	}, []string{"result"})
)

type Service struct {
	Repo     Repository
	Pricing  Pricing
	Catalog  Catalog
	Payments Payments
	// PaymentReturnURL is the app page the user lands on after the gateway;
	// order_id is added to it. Display only: it never decides the payment.
	PaymentReturnURL string
	Log              *slog.Logger
	Now              func() time.Time
	// StuckAfter: Processing longer than this counts as stuck (default 10m).
	StuckAfter time.Duration
	// Risk holds the fraud-control limits (zero values take the defaults).
	Risk RiskLimits
	// Providers is provider-engine (the saga's supplier side).
	Providers Providers
	// PaymentList reads payment-service's payments for reconciliation.
	PaymentList PaymentLister
	// AutoRefundMax: after a definitive top-up failure, payments up to this
	// amount (IRR, minor units) are refunded at once; larger ones wait for a
	// person's approval. 0: every refund waits for approval.
	AutoRefundMax int64
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

// ---- create -----------------------------------------------------------------

type CreateInput struct {
	UserID          uuid.UUID
	IdempotencyKey  string
	QuoteID         uuid.UUID
	RecipientMSISDN string
}

// Create places an order from a quote. It is idempotent on
// (user, Idempotency-Key): replay=true means the order already existed.
func (s *Service) Create(ctx context.Context, in CreateInput) (o domain.Order, replay bool, err error) {
	o, replay, err = s.create(ctx, in)
	result := "created"
	switch {
	case err != nil:
		result = apperr.From(err).Code
	case replay:
		result = "replay"
	}
	createTotal.WithLabelValues(result).Inc()
	return o, replay, err
}

func (s *Service) create(ctx context.Context, in CreateInput) (domain.Order, bool, error) {
	if err := domain.ValidateRecipient(in.RecipientMSISDN); err != nil {
		return domain.Order{}, false, apperr.Validation("invalid recipient", map[string]any{"recipient_msisdn": err.Error()})
	}
	id := domain.OrderID(in.UserID, in.IdempotencyKey)
	if prev, err := s.replay(ctx, id, in); prev != nil || err != nil {
		return derefOrder(prev), prev != nil, err
	}

	q, err := s.Pricing.Quote(ctx, in.QuoteID)
	if err != nil {
		return domain.Order{}, false, s.peerError(err, CodePricingUnavailable, "pricing")
	}
	if q == nil || q.UserID != in.UserID {
		return domain.Order{}, false, apperr.BusinessRule(CodeQuoteNotFound, "quote not found")
	}
	now := s.now()
	if q.ConsumedByOrderID == nil || *q.ConsumedByOrderID != id {
		// Cheap pre-checks; pricing's consume below stays authoritative.
		if q.ConsumedAt != nil {
			return domain.Order{}, false, apperr.New(http.StatusConflict, CodeQuoteConsumed, "quote already used by another order")
		}
		if !now.Before(q.ExpiresAt) {
			return domain.Order{}, false, apperr.BusinessRule(CodeQuoteExpired, "quote expired, request a new one")
		}
	}

	op, err := s.Catalog.DetectOperator(ctx, in.RecipientMSISDN)
	if err != nil {
		return domain.Order{}, false, s.peerError(err, CodeCatalogUnavailable, "catalog")
	}
	if op == "" {
		return domain.Order{}, false, apperr.BusinessRule(CodeOperatorNotDetected, "no operator serves this number")
	}
	if op != q.Product.OperatorCode {
		return domain.Order{}, false, apperr.BusinessRule(CodeMSISDNOperatorMismatch, "the number belongs to another operator than the product").
			WithDetails(map[string]any{"detected_operator": op, "product_operator": q.Product.OperatorCode})
	}

	// Fraud controls before the quote is used up; repeated inside the
	// storing transaction below, where they are authoritative.
	if err := s.precheck(ctx, in.UserID, in.RecipientMSISDN, q.PayAmount); err != nil {
		return domain.Order{}, false, s.riskRefusal(ctx, in.UserID, in.RecipientMSISDN, err)
	}

	consumed, err := s.Pricing.Consume(ctx, q.ID, id, in.UserID)
	if err != nil {
		return domain.Order{}, false, s.peerError(err, CodePricingUnavailable, "pricing")
	}

	seq, err := s.Repo.NextOrderSeq(ctx)
	if err != nil {
		return domain.Order{}, false, err
	}
	cid := reqctx.CorrelationID(ctx)
	if cid == "" {
		cid = id.String()
	}
	o := domain.Order{
		ID: id, OrderNo: domain.FormatOrderNo(now, seq), UserID: in.UserID, Status: domain.StatusCreated,
		Product: domain.ProductSnapshot{
			ProductID: consumed.ProductID, Code: consumed.Product.Code, Type: consumed.Product.Type,
			OperatorCode: consumed.Product.OperatorCode, NameFA: consumed.Product.NameFA, NamePRS: consumed.Product.NamePRS,
			NamePS: consumed.Product.NamePS, NameEN: consumed.Product.NameEN, FaceValue: consumed.FaceValue,
			DataMB: consumed.Product.DataMB, ValidityDays: consumed.Product.ValidityDays,
		},
		Price: domain.PriceSnapshot{
			QuoteID: consumed.ID, FxRateID: consumed.FxRateID, FxRate: consumed.FxRate,
			Breakdown: consumed.Breakdown, PayAmount: consumed.PayAmount,
		},
		RecipientMSISDN: in.RecipientMSISDN, PayAmount: consumed.PayAmount, CorrelationID: cid,
		IdempotencyKey: in.IdempotencyKey, Version: 1, CreatedAt: now, UpdatedAt: now,
	}
	h := domain.StatusChange{OrderID: id, To: domain.StatusCreated, Actor: domain.ActorUser, ActorID: ptr(in.UserID.String()), CreatedAt: now}
	ev, err := s.event(ctx, o, "OrderCreated", map[string]any{
		"order_id": o.ID, "order_no": o.OrderNo, "user_id": o.UserID, "quote_id": o.Price.QuoteID,
		"product_id": o.Product.ProductID, "recipient_msisdn": o.RecipientMSISDN, "pay_amount": o.PayAmount,
	})
	if err != nil {
		return domain.Order{}, false, err
	}
	guard := RiskGuard{Query: s.riskQuery(in.UserID, in.RecipientMSISDN), Limits: s.Risk, Amount: o.PayAmount}
	if err := s.Repo.Create(ctx, o, h, []Event{ev}, guard); err != nil {
		var re *riskError
		if errors.As(err, &re) {
			return domain.Order{}, false, s.riskRefusal(ctx, in.UserID, in.RecipientMSISDN, err)
		}
		if errors.Is(err, ErrDuplicate) {
			// A concurrent request with the same key won the race.
			prev, err := s.replay(ctx, id, in)
			if prev != nil || err != nil {
				return derefOrder(prev), prev != nil, err
			}
		}
		return domain.Order{}, false, err
	}
	ordersTotal.WithLabelValues(string(domain.StatusCreated)).Inc()
	s.Log.InfoContext(reqctx.WithOrderID(ctx, o.ID.String()), "order created", "order_no", o.OrderNo,
		"quote_id", o.Price.QuoteID, "pay_amount", o.PayAmount.Amount, "pay_currency", o.PayAmount.Currency)
	return o, false, nil
}

// replay returns the stored order for this id when the same request was
// already accepted, or IDEMPOTENCY_KEY_MISMATCH when the key was used for
// another quote or recipient.
func (s *Service) replay(ctx context.Context, id uuid.UUID, in CreateInput) (*domain.Order, error) {
	prev, err := s.Repo.Get(ctx, id)
	if err != nil || prev == nil {
		return nil, err
	}
	if prev.Price.QuoteID != in.QuoteID || prev.RecipientMSISDN != in.RecipientMSISDN {
		return nil, apperr.New(http.StatusConflict, apperr.CodeIdempotencyMismatch,
			"Idempotency-Key was already used with a different request")
	}
	return prev, nil
}

// peerError passes a peer's business refusal (*apperr.Error with 4xx)
// through and turns anything else into 503.
func (s *Service) peerError(err error, code, peer string) error {
	var ae *apperr.Error
	if errors.As(err, &ae) && ae.Status >= 400 && ae.Status < 500 {
		return ae
	}
	s.Log.Error(peer+" call failed", "error", err)
	return apperr.New(http.StatusServiceUnavailable, code, peer+" is unavailable, try again").Wrap(err)
}

// ---- read -------------------------------------------------------------------

// Get returns an order. With owner set, someone else's order is "not found".
func (s *Service) Get(ctx context.Context, id uuid.UUID, owner *uuid.UUID) (domain.Order, error) {
	o, err := s.Repo.Get(ctx, id)
	if err != nil {
		return domain.Order{}, err
	}
	if o == nil || (owner != nil && o.UserID != *owner) {
		return domain.Order{}, apperr.NotFound("order not found")
	}
	return *o, nil
}

const MaxLimit = 100

// List returns a page, newest first, and the cursor of the next page.
func (s *Service) List(ctx context.Context, q ListQuery) ([]domain.Order, *Cursor, error) {
	if q.Limit <= 0 || q.Limit > MaxLimit {
		q.Limit = map[bool]int{true: MaxLimit, false: 20}[q.Limit > MaxLimit]
	}
	if q.Stuck {
		q.StuckAfter = s.now().Add(-s.stuckAfter())
	}
	want := q.Limit
	q.Limit++
	items, err := s.Repo.List(ctx, q)
	if err != nil {
		return nil, nil, err
	}
	if len(items) <= want {
		return items, nil, nil
	}
	items = items[:want]
	last := items[want-1]
	return items, &Cursor{CreatedAt: last.CreatedAt, ID: last.ID}, nil
}

// StuckAfterDuration is how long a step may take before it counts as stuck.
func (s *Service) StuckAfterDuration() time.Duration { return s.stuckAfter() }

func (s *Service) stuckAfter() time.Duration {
	if s.StuckAfter > 0 {
		return s.StuckAfter
	}
	return 10 * time.Minute
}

type Timeline struct {
	Order   domain.Order
	Entries []domain.StatusChange
}

func (s *Service) Timeline(ctx context.Context, id uuid.UUID, owner *uuid.UUID) (Timeline, error) {
	o, err := s.Get(ctx, id, owner)
	if err != nil {
		return Timeline{}, err
	}
	h, err := s.Repo.History(ctx, id)
	if err != nil {
		return Timeline{}, err
	}
	return Timeline{Order: o, Entries: h}, nil
}

// ---- pay --------------------------------------------------------------------------

type PayResult struct {
	PaymentID   uuid.UUID
	RedirectURL string
}

// Pay opens the order's payment in payment-service and moves the order to
// AwaitingPayment. It is idempotent: paying again returns the same open
// payment. Whether the payment succeeded is decided later, only by
// payment-service's server-side verification.
func (s *Service) Pay(ctx context.Context, id, owner uuid.UUID, gateway string) (PayResult, error) {
	o, err := s.Get(ctx, id, &owner)
	if err != nil {
		return PayResult{}, err
	}
	if o.Status != domain.StatusCreated && o.Status != domain.StatusAwaitingPayment {
		return PayResult{}, apperr.InvalidTransition(string(o.Status), string(domain.StatusAwaitingPayment)).
			WithDetails(map[string]any{"from": o.Status, "to": domain.StatusAwaitingPayment})
	}
	ctx = reqctx.WithCorrelationID(reqctx.WithOrderID(ctx, o.ID.String()), o.CorrelationID)
	pi, err := s.Payments.CreateIntent(ctx, PaymentRequest{
		OrderID: o.ID, UserID: o.UserID, Amount: o.PayAmount, Gateway: gateway, ReturnURL: s.returnURL(o.ID),
	})
	if err != nil {
		return PayResult{}, s.peerError(err, CodePaymentUnavailable, "payment")
	}
	if pi.RedirectURL == nil {
		// Paid, failed or expired already: nothing left to pay.
		return PayResult{}, apperr.BusinessRule(CodePaymentClosed, "this order's payment is already closed").
			WithDetails(map[string]any{"payment_id": pi.ID, "payment_status": pi.Status})
	}
	if o.Status == domain.StatusCreated {
		_, err := s.transition(ctx, id, &owner, domain.Change{
			To: domain.StatusAwaitingPayment, Actor: domain.ActorSystem, Reason: "payment started", PaymentID: &pi.ID,
		}, nil)
		if err != nil {
			// A concurrent pay call may have linked the same intent first.
			cur, gerr := s.Get(ctx, id, &owner)
			if gerr != nil || cur.Status != domain.StatusAwaitingPayment || cur.PaymentID == nil || *cur.PaymentID != pi.ID {
				return PayResult{}, err
			}
		}
	}
	return PayResult{PaymentID: pi.ID, RedirectURL: *pi.RedirectURL}, nil
}

func (s *Service) returnURL(orderID uuid.UUID) string {
	u, err := url.Parse(s.PaymentReturnURL)
	if err != nil || s.PaymentReturnURL == "" {
		u, _ = url.Parse("http://localhost:8080/demo/")
	}
	q := u.Query()
	q.Set("order_id", orderID.String())
	u.RawQuery = q.Encode()
	return u.String()
}

// ---- status changes -----------------------------------------------------------

// Cancel is allowed only before payment. owner restricts it to the order's user.
func (s *Service) Cancel(ctx context.Context, id uuid.UUID, owner *uuid.UUID, actor domain.Actor, actorID, reason string) (domain.Order, error) {
	if reason == "" {
		reason = "cancelled by " + string(actor)
	}
	return s.transition(ctx, id, owner, domain.Change{To: domain.StatusCancelled, Actor: actor, ActorID: actorID, Reason: reason}, nil)
}

// CancelByAdmin cancels before payment and writes the audit entry with it.
func (s *Service) CancelByAdmin(ctx context.Context, id uuid.UUID, a Admin, reason string) (domain.Order, error) {
	return s.transitionWith(ctx, id, nil, domain.Change{To: domain.StatusCancelled, Actor: domain.ActorAdmin, ActorID: a.ID, Reason: reason},
		nil, s.auditStatus(ctx, a, "order.cancel", id, reason))
}

func (s *Service) auditStatus(ctx context.Context, a Admin, action string, id uuid.UUID, reason string) func(before, after domain.Order) SaveExtras {
	return func(before, after domain.Order) SaveExtras {
		return SaveExtras{Audit: s.audit(ctx, a, action, "order", id.String(), reason,
			map[string]any{"status": before.Status, "version": before.Version},
			map[string]any{"status": after.Status, "version": after.Version})}
	}
}

func (s *Service) transition(ctx context.Context, id uuid.UUID, owner *uuid.UUID, c domain.Change,
	evs func(o domain.Order) ([]Event, error)) (domain.Order, error) {
	return s.transitionWith(ctx, id, owner, c, evs, nil)
}

func (s *Service) transitionWith(ctx context.Context, id uuid.UUID, owner *uuid.UUID, c domain.Change,
	evs func(o domain.Order) ([]Event, error), extras func(before, after domain.Order) SaveExtras) (domain.Order, error) {
	return s.transitionOwned(ctx, id, owner, c, nil, evs, extras)
}

// transitionFull is transitionWith for any order (no owner check), with
// saga bookkeeping changed in the same write.
func (s *Service) transitionFull(ctx context.Context, id uuid.UUID, c domain.Change, mutate func(o *domain.Order),
	evs func(o domain.Order) ([]Event, error), extras func(before, after domain.Order) SaveExtras) (domain.Order, error) {
	return s.transitionOwned(ctx, id, nil, c, mutate, evs, extras)
}

// transitionOwned applies one status change with optimistic locking; on a
// version conflict it re-reads and tries again (up to 3 times). A held order
// does not move: a person decides first.
func (s *Service) transitionOwned(ctx context.Context, id uuid.UUID, owner *uuid.UUID, c domain.Change, mutate func(o *domain.Order),
	evs func(o domain.Order) ([]Event, error), extras func(before, after domain.Order) SaveExtras) (domain.Order, error) {
	return s.transitionCore(ctx, id, owner, c, mutate, evs, extras, "")
}

// transitionCore is transitionOwned; heldFor names the one hold reason a
// two-person decision may resolve with this change (mutate clears it).
func (s *Service) transitionCore(ctx context.Context, id uuid.UUID, owner *uuid.UUID, c domain.Change, mutate func(o *domain.Order),
	evs func(o domain.Order) ([]Event, error), extras func(before, after domain.Order) SaveExtras, heldFor string) (domain.Order, error) {
	for range 3 {
		o, err := s.Get(ctx, id, owner)
		if err != nil {
			return domain.Order{}, err
		}
		if o.HeldReason != nil && (heldFor == "" || *o.HeldReason != heldFor) {
			return domain.Order{}, apperr.New(http.StatusConflict, CodeOrderHeld, "the order is held for review").
				WithDetails(map[string]any{"reason": *o.HeldReason})
		}
		before := o
		prev, from := o.Version, o.Status
		h, err := o.Apply(c, s.now())
		if err != nil {
			var te *domain.TransitionError
			if errors.As(err, &te) {
				return domain.Order{}, apperr.InvalidTransition(string(te.From), string(te.To)).
					WithDetails(map[string]any{"from": te.From, "to": te.To, "actor": te.Actor, "actor_not_allowed": te.ActorNotAllowed})
			}
			return domain.Order{}, err
		}
		o.Version = prev + 1
		if mutate != nil {
			mutate(&o)
		}
		var list []Event
		if evs != nil {
			if list, err = evs(o); err != nil {
				return domain.Order{}, err
			}
		}
		var x SaveExtras
		if extras != nil {
			x = extras(before, o)
		}
		err = s.Repo.Save(ctx, o, prev, h, list, x)
		if errors.Is(err, ErrVersionConflict) {
			continue
		}
		if err != nil {
			return domain.Order{}, err
		}
		ordersTotal.WithLabelValues(string(o.Status)).Inc()
		s.Log.InfoContext(reqctx.WithOrderID(ctx, o.ID.String()), "order status changed",
			"from", from, "to", o.Status, "actor", c.Actor, "reason", c.Reason)
		return o, nil
	}
	return domain.Order{}, apperr.New(http.StatusConflict, CodeConcurrentModification, "order changed concurrently, try again")
}

// event builds an envelope carrying the order's own correlation id, so the
// whole lifecycle shares one correlation_id.
func (s *Service) event(ctx context.Context, o domain.Order, typ string, payload any) (Event, error) {
	ctx = reqctx.WithCorrelationID(ctx, o.CorrelationID)
	env, err := events.New(ctx, Producer, typ, 1, o.ID.String(), payload)
	if err != nil {
		return Event{}, err
	}
	return Event{RoutingKey: events.RoutingKey("order", typ), Envelope: env}, nil
}

// ---- expiry -----------------------------------------------------------------

// ExpireUnpaid cancels orders left unpaid for domain.UnpaidTimeout, after
// checking with payment-service that no money moved (see cancelUnpaid).
func (s *Service) ExpireUnpaid(ctx context.Context) (int, error) {
	ids, err := s.Repo.UnpaidBefore(ctx, s.now().Add(-domain.UnpaidTimeout), 100)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, id := range ids {
		done, err := s.cancelUnpaid(ctx, id)
		if err != nil {
			s.Log.ErrorContext(ctx, "expire order failed", "order_id", id, "error", err)
			continue
		}
		if done {
			n++
		}
	}
	return n, nil
}

// ordersAttention: what needs a person now, for dashboards and alerts
// (same definitions as the panel's dashboard).
var ordersAttention = promauto.NewGaugeVec(prometheus.GaugeOpts{
	Name: "orders_attention",
	Help: "Orders that need a person now: stuck (Paid/Processing/RefundPending past the stuck threshold), held, pending_approvals.",
}, []string{"kind"})

// refreshAttention updates the orders_attention gauge.
func (s *Service) refreshAttention(ctx context.Context) {
	now := s.now()
	st, err := s.Repo.Stats(ctx, now.Add(-24*time.Hour), now.Add(-s.stuckAfter()))
	if err != nil {
		if ctx.Err() == nil {
			s.Log.ErrorContext(ctx, "attention gauge refresh failed", "error", err)
		}
		return
	}
	ordersAttention.WithLabelValues("stuck").Set(float64(st.Stuck))
	ordersAttention.WithLabelValues("held").Set(float64(st.Held))
	ordersAttention.WithLabelValues("pending_approvals").Set(float64(st.PendingApprovals))
}

// RunExpiry sweeps every interval until ctx ends (and refreshes the
// orders_attention gauge).
func (s *Service) RunExpiry(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		s.refreshAttention(ctx)
		if n, err := s.ExpireUnpaid(ctx); err != nil && ctx.Err() == nil {
			s.Log.ErrorContext(ctx, "expiry sweep failed", "error", err)
		} else if n > 0 {
			s.Log.InfoContext(ctx, "expired unpaid orders", "count", n)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func ptr[T any](v T) *T { return &v }

func derefOrder(o *domain.Order) domain.Order {
	if o == nil {
		return domain.Order{}
	}
	return *o
}
