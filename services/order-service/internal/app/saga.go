package app

// The saga (M1.7, ADR-0013): order-service orchestrates payment-service and
// provider-engine through their events and APIs.
//
//	PaymentSucceeded  → check it is this order's payment, user and locked
//	                    amount → Paid (otherwise held for a person)
//	dispatcher        → hand the Paid order to provider-engine → Processing
//	SupplierOrder*    → Completed, or SupplierFailed → refund policy
//	RefundCompleted   → Refunded
//
// Every handler runs inside the event's transaction (processed_events), so
// a redelivered or replayed event changes nothing a second time.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/siavashbnd/jslmport/services/order-service/internal/domain"
	"github.com/siavashbnd/jslmport/shared/go/apperr"
	"github.com/siavashbnd/jslmport/shared/go/events"
	"github.com/siavashbnd/jslmport/shared/go/money"
	"github.com/siavashbnd/jslmport/shared/go/reqctx"
)

// SystemActor is the audit identity of decisions taken by order-service
// itself. Admins can never use this id (see the HTTP adapter).
const SystemActor = "system"

const (
	CodeOrderHeld            = "ORDER_HELD_FOR_REVIEW"
	CodeRefundApprovalOpen   = "REFUND_APPROVAL_PENDING"
	CodeProviderUnavailable  = "PROVIDER_ENGINE_UNAVAILABLE"
	CodeRetryNotConfirmed    = "RETRY_NOT_CONFIRMED"
	CodeSupplierOrderMissing = "SUPPLIER_ORDER_NOT_LINKED"
)

// ErrForeignEvent marks an event that must not be acted on (wrong producer
// or an order this service does not know). The consumer dead-letters it.
var ErrForeignEvent = errors.New("event rejected")

var (
	sagaEvents = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "order_saga_events_total",
		Help: "Events handled by the order saga, by type and outcome.",
	}, []string{"event_type", "outcome"})
	ordersHeld = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "order_held_total",
		Help: "Orders held for a person because a payment or top-up did not match the order, by reason.",
	}, []string{"reason"})
	dispatchFailures = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "order_dispatch_failures_total",
		Help: "Failed hand-overs of paid orders to provider-engine, by kind (transient, refused).",
	}, []string{"kind"})
	refundDecisions = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "order_refund_decisions_total",
		Help: "Refund decisions after a definitive top-up failure: automatic or sent for human approval.",
	}, []string{"decision"})
	sagaCritical = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "order_saga_critical_total",
		Help: "Events that contradict the order's state and may mean money or a top-up was given twice.",
	}, []string{"kind"})
)

// expectedProducer: who may publish each event the saga acts on.
var expectedProducer = map[string]string{
	"PaymentSucceeded":         "payment-service",
	"PaymentFailed":            "payment-service",
	"PaymentHeldForReview":     "payment-service",
	"RefundCompleted":          "payment-service",
	"SupplierOrderCreated":     "provider-engine",
	"SupplierOrderUnderReview": "provider-engine",
	"SupplierOrderSucceeded":   "provider-engine",
	"SupplierOrderFailed":      "provider-engine",
}

// HandleEvent applies one event to its order. Unknown event types are
// acknowledged and ignored.
func (s *Service) HandleEvent(ctx context.Context, env events.Envelope) error {
	want, ok := expectedProducer[env.EventType]
	if !ok {
		return nil
	}
	if env.Producer != want {
		sagaEvents.WithLabelValues(env.EventType, "rejected").Inc()
		s.Log.ErrorContext(ctx, "event from an unexpected producer rejected", "event_type", env.EventType, "producer", env.Producer)
		return fmt.Errorf("%w: %s from %q", ErrForeignEvent, env.EventType, env.Producer)
	}
	var p sagaPayload
	if err := json.Unmarshal(env.Payload, &p); err != nil {
		return fmt.Errorf("%w: decode %s: %w", ErrForeignEvent, env.EventType, err)
	}
	ctx = reqctx.WithOrderID(ctx, p.OrderID.String())
	o, err := s.Repo.Get(ctx, p.OrderID)
	if err != nil {
		return err
	}
	if o == nil {
		sagaEvents.WithLabelValues(env.EventType, "unknown_order").Inc()
		s.Log.ErrorContext(ctx, "event for an unknown order", "event_type", env.EventType)
		return fmt.Errorf("%w: unknown order %s", ErrForeignEvent, p.OrderID)
	}
	ctx = reqctx.WithCorrelationID(ctx, o.CorrelationID)
	if o.HeldReason != nil && env.EventType != "SupplierOrderCreated" {
		// A held order does not move on its own. What arrives meanwhile is
		// kept (append-only) for the person who resolves it, and acknowledged.
		sagaEvents.WithLabelValues(env.EventType, "recorded_while_held").Inc()
		s.Log.WarnContext(ctx, "event for a held order recorded, not applied", "event_type", env.EventType, "held_reason", *o.HeldReason)
		return s.Repo.RecordRisk(ctx, RiskEvent{Rule: "event_while_held", UserID: &o.UserID, RecipientMSISDN: o.RecipientMSISDN,
			OrderID: &o.ID, CreatedAt: s.now(), Details: map[string]any{
				"event_id": env.EventID, "event_type": env.EventType, "held_reason": *o.HeldReason,
				"payment_id": p.PaymentID, "amount": p.Amount, "supplier_order_id": p.SupplierOrderID,
				"provider_code": p.ProviderCode, "error": p.Error, "refund_ref": p.RefundRef,
			}})
	}
	var outcome string
	switch env.EventType {
	case "PaymentSucceeded":
		outcome, err = s.onPaymentSucceeded(ctx, *o, p)
	case "PaymentFailed":
		outcome, err = s.onPaymentFailed(ctx, *o, p)
	case "PaymentHeldForReview":
		outcome, err = s.onPaymentHeld(ctx, *o, p)
	case "SupplierOrderCreated":
		outcome = "ignored" // the dispatcher links the supplier order itself
	case "SupplierOrderUnderReview":
		outcome, err = s.onSupplierUnderReview(ctx, *o, p)
	case "SupplierOrderSucceeded":
		outcome, err = s.onSupplierSucceeded(ctx, *o, p)
	case "SupplierOrderFailed":
		outcome, err = s.onSupplierFailed(ctx, *o, p)
	case "RefundCompleted":
		outcome, err = s.onRefundCompleted(ctx, *o, p)
	}
	if err != nil {
		return err
	}
	sagaEvents.WithLabelValues(env.EventType, outcome).Inc()
	return nil
}

// sagaPayload holds the fields of every event the saga reads.
type sagaPayload struct {
	OrderID          uuid.UUID          `json:"order_id"`
	PaymentID        *uuid.UUID         `json:"payment_id"`
	UserID           *uuid.UUID         `json:"user_id"`
	Amount           *money.Money       `json:"amount"`
	GatewayReference string             `json:"gateway_reference"`
	Reason           string             `json:"reason"`
	SupplierOrderID  *uuid.UUID         `json:"supplier_order_id"`
	ProviderCode     string             `json:"provider_code"`
	ProviderRef      string             `json:"provider_reference"`
	FaceValue        *money.Money       `json:"face_value"`
	Error            *SupplierErrorInfo `json:"error"`
	RefundRef        string             `json:"refund_ref"`
	ReviewReason     string             `json:"review_reason"`
	PaidAmount       *money.Money       `json:"paid_amount"`
}

// ---- payment --------------------------------------------------------------------

func (s *Service) onPaymentSucceeded(ctx context.Context, o domain.Order, p sagaPayload) (string, error) {
	if o.HeldReason != nil {
		return "already_held", nil
	}
	// The second, independent check of the money (the first is in
	// payment-service): this order's payment, this user, the locked amount.
	switch {
	case p.PaymentID == nil || p.UserID == nil || p.Amount == nil:
		return "", fmt.Errorf("%w: PaymentSucceeded without payment, user or amount", ErrForeignEvent)
	case o.PaymentID != nil && *o.PaymentID != *p.PaymentID, *p.UserID != o.UserID:
		return "held", s.hold(ctx, o.ID, domain.HoldPaymentMismatch, map[string]any{
			"payment_id": p.PaymentID, "order_payment_id": o.PaymentID, "user_matches": *p.UserID == o.UserID})
	case *p.Amount != o.PayAmount:
		return "held", s.hold(ctx, o.ID, domain.HoldAmountMismatch, map[string]any{
			"paid": p.Amount, "locked": o.PayAmount, "payment_id": p.PaymentID})
	}
	switch o.Status {
	case domain.StatusCreated:
		// The payment was opened but the order had not recorded it yet.
		if _, err := s.transitionFull(ctx, o.ID, domain.Change{To: domain.StatusAwaitingPayment, Actor: domain.ActorSystem,
			PaymentID: p.PaymentID, Reason: "payment opened"}, nil, nil, nil); err != nil {
			return "", err
		}
		fallthrough
	case domain.StatusAwaitingPayment:
		reason := "bank confirmed the payment"
		if p.GatewayReference != "" {
			reason += " (reference " + p.GatewayReference + ")"
		}
		_, err := s.transitionFull(ctx, o.ID, domain.Change{To: domain.StatusPaid, Actor: domain.ActorSystem, Reason: reason},
			func(o *domain.Order) { now := s.now(); o.NextDispatchAt = &now }, nil, nil)
		return "paid", err
	case domain.StatusCancelled, domain.StatusPaymentFailed:
		// Money was taken for an order that is already closed: never
		// delivered, never silently kept. A person refunds it.
		paymentConflicts.Inc()
		return "held", s.hold(ctx, o.ID, domain.HoldPaidAfterClose, map[string]any{"status": o.Status, "payment_id": p.PaymentID})
	default:
		return "duplicate", nil // already paid and moving on
	}
}

// onPaymentHeld holds the order at once when payment-service held its
// payment (the bank's amount does not match the price): never paid, never
// topped up; people decide (two-person refund of what the bank captured).
func (s *Service) onPaymentHeld(ctx context.Context, o domain.Order, p sagaPayload) (string, error) {
	if p.PaymentID == nil || (o.PaymentID != nil && *o.PaymentID != *p.PaymentID) {
		s.Log.ErrorContext(ctx, "PaymentHeldForReview for another payment of this order", "payment_id", p.PaymentID)
		return "", fmt.Errorf("%w: held payment is not this order's", ErrForeignEvent)
	}
	if o.Status != domain.StatusAwaitingPayment {
		sagaCritical.WithLabelValues("payment_held_after_close").Inc()
	}
	return "held", s.hold(ctx, o.ID, HeldPaymentReview, map[string]any{
		"payment_id": p.PaymentID, "review_reason": p.ReviewReason, "paid_amount": p.PaidAmount,
		"locked": o.PayAmount, "status": o.Status})
}

func (s *Service) onPaymentFailed(ctx context.Context, o domain.Order, p sagaPayload) (string, error) {
	if p.PaymentID != nil && o.PaymentID != nil && *p.PaymentID != *o.PaymentID {
		s.Log.WarnContext(ctx, "PaymentFailed for another payment of this order ignored", "payment_id", p.PaymentID)
		return "ignored", nil
	}
	switch o.Status {
	case domain.StatusCreated:
		if _, err := s.transitionFull(ctx, o.ID, domain.Change{To: domain.StatusAwaitingPayment, Actor: domain.ActorSystem,
			PaymentID: p.PaymentID, Reason: "payment opened"}, nil, nil, nil); err != nil {
			return "", err
		}
		fallthrough
	case domain.StatusAwaitingPayment:
		reason := "payment failed"
		if p.Reason != "" {
			reason += ": " + p.Reason
		}
		_, err := s.transitionFull(ctx, o.ID, domain.Change{To: domain.StatusPaymentFailed, Actor: domain.ActorSystem, Reason: reason},
			nil, nil, nil)
		return "payment_failed", err
	default:
		return "ignored", nil
	}
}

func (s *Service) onRefundCompleted(ctx context.Context, o domain.Order, p sagaPayload) (string, error) {
	if p.PaymentID == nil || o.PaymentID == nil || *p.PaymentID != *o.PaymentID {
		s.Log.ErrorContext(ctx, "RefundCompleted for another payment", "payment_id", p.PaymentID)
		return "", fmt.Errorf("%w: refund of another payment", ErrForeignEvent)
	}
	if o.Status != domain.StatusRefundPending {
		// e.g. a person refunded a held order directly at payment-service.
		s.Log.InfoContext(ctx, "refund completed outside the order's refund step", "status", o.Status, "refund_ref", p.RefundRef)
		return "recorded", nil
	}
	if p.Amount == nil || *p.Amount != o.PayAmount {
		s.Log.ErrorContext(ctx, "partial or different refund: order stays RefundPending for a person",
			"refunded", p.Amount, "paid", o.PayAmount)
		return "partial", nil
	}
	_, err := s.transitionFull(ctx, o.ID, domain.Change{To: domain.StatusRefunded, Actor: domain.ActorSystem,
		Reason: "bank confirmed the refund"}, nil, nil, nil)
	return "refunded", err
}

// ---- supplier -------------------------------------------------------------------

// linkedSupplier checks that a supplier event names this order's supplier
// order (when it is already linked).
func linkedSupplier(o domain.Order, p sagaPayload) error {
	if p.SupplierOrderID == nil {
		return fmt.Errorf("%w: supplier event without supplier_order_id", ErrForeignEvent)
	}
	if o.ProviderRequestID != nil && *o.ProviderRequestID != *p.SupplierOrderID {
		return fmt.Errorf("%w: supplier order %s is not this order's", ErrForeignEvent, p.SupplierOrderID)
	}
	return nil
}

func (s *Service) onSupplierUnderReview(ctx context.Context, o domain.Order, p sagaPayload) (string, error) {
	if err := linkedSupplier(o, p); err != nil {
		return "", err
	}
	if o.Status != domain.StatusPaid && o.Status != domain.StatusProcessing {
		return "ignored", nil
	}
	reason := p.Reason
	if reason != "unknown" && reason != "needs_review" {
		reason = "unknown"
	}
	return "under_review", s.updateSaga(ctx, o.ID, func(o *domain.Order) (bool, []Event, SaveExtras, error) {
		now := s.now()
		o.SupplierReview, o.SupplierReviewAt = &reason, &now
		return true, nil, SaveExtras{}, nil
	})
}

func (s *Service) onSupplierSucceeded(ctx context.Context, o domain.Order, p sagaPayload) (string, error) {
	if err := linkedSupplier(o, p); err != nil {
		return "", err
	}
	if p.FaceValue == nil || *p.FaceValue != o.Product.FaceValue {
		sagaCritical.WithLabelValues("face_value_differs").Inc()
		return "held", s.hold(ctx, o.ID, "supplier_face_value_mismatch", map[string]any{
			"supplier": p.FaceValue, "order": o.Product.FaceValue})
	}
	switch o.Status {
	case domain.StatusPaid:
		// The event overtook the dispatcher's own bookkeeping.
		if _, err := s.transitionFull(ctx, o.ID, domain.Change{To: domain.StatusProcessing, Actor: domain.ActorSystem,
			SupplierOrderID: p.SupplierOrderID, Reason: "provider-engine accepted the order"},
			clearDispatch, s.processingEvent(ctx), nil); err != nil {
			return "", err
		}
		fallthrough
	case domain.StatusProcessing:
		_, err := s.transitionFull(ctx, o.ID, domain.Change{To: domain.StatusCompleted, Actor: domain.ActorSystem,
			SupplierOrderID: p.SupplierOrderID, Reason: "top-up confirmed by " + p.ProviderCode},
			func(o *domain.Order) { o.SupplierReview, o.SupplierReviewAt, o.RetryPending = nil, nil, false },
			func(o domain.Order) ([]Event, error) {
				ev, err := s.event(ctx, o, "OrderCompleted", map[string]any{
					"order_id": o.ID, "order_no": o.OrderNo, "user_id": o.UserID, "recipient_msisdn": o.RecipientMSISDN,
					"product_name_fa": o.Product.NameFA, "product_name_prs": o.Product.NamePRS,
					"product_name_ps": o.Product.NamePS, "product_name_en": o.Product.NameEN,
					"pay_amount": o.PayAmount, "provider_reference": p.ProviderRef,
				})
				return []Event{ev}, err
			}, nil)
		return "completed", err
	case domain.StatusCompleted:
		return "duplicate", nil
	default:
		// SupplierFailed, RefundPending, Refunded: the top-up went through
		// after it was declared failed. Stop any refund and alert.
		sagaCritical.WithLabelValues("success_after_failure").Inc()
		s.Log.ErrorContext(ctx, "top-up succeeded after the order was declared failed", "status", o.Status)
		return "held", s.hold(ctx, o.ID, "supplier_succeeded_after_failure", map[string]any{"status": o.Status})
	}
}

func (s *Service) onSupplierFailed(ctx context.Context, o domain.Order, p sagaPayload) (string, error) {
	if err := linkedSupplier(o, p); err != nil {
		return "", err
	}
	code := "UNKNOWN"
	if p.Error != nil {
		code = p.Error.Code
	}
	switch o.Status {
	case domain.StatusPaid, domain.StatusProcessing:
		if _, err := s.transitionFull(ctx, o.ID, domain.Change{To: domain.StatusSupplierFailed, Actor: domain.ActorSystem,
			SupplierOrderID: p.SupplierOrderID, Reason: "top-up failed definitively: " + code},
			func(o *domain.Order) {
				clearDispatch(o)
				o.SupplierReview, o.SupplierReviewAt, o.RetryPending = nil, nil, false
				o.FailureReason = &code
			}, nil, nil); err != nil {
			return "", err
		}
		return "supplier_failed", s.applyRefundPolicy(ctx, o.ID, "top-up failed definitively: "+code)
	case domain.StatusCompleted:
		sagaCritical.WithLabelValues("failure_after_success").Inc()
		s.Log.ErrorContext(ctx, "supplier reported a failure for a completed order", "code", code)
		return "conflict", nil
	default:
		return "duplicate", nil
	}
}

func clearDispatch(o *domain.Order) {
	o.DispatchAttempts, o.NextDispatchAt, o.DispatchError = 0, nil, nil
}

func (s *Service) processingEvent(ctx context.Context) func(o domain.Order) ([]Event, error) {
	return func(o domain.Order) ([]Event, error) {
		ev, err := s.event(ctx, o, "OrderProcessing", map[string]any{
			"order_id": o.ID, "order_no": o.OrderNo, "user_id": o.UserID,
			"product_id": o.Product.ProductID, "recipient_msisdn": o.RecipientMSISDN,
		})
		return []Event{ev}, err
	}
}

// ---- refund policy ----------------------------------------------------------------

// applyRefundPolicy runs once an order is SupplierFailed (definitively: the
// top-up did not happen). Up to AutoRefundMax the money goes back at once;
// above it a refund request waits for a person's approval. Both are written
// to the append-only audit log. A held order is never refunded automatically.
func (s *Service) applyRefundPolicy(ctx context.Context, id uuid.UUID, why string) error {
	o, err := s.Get(ctx, id, nil)
	if err != nil {
		return err
	}
	if o.Status != domain.StatusSupplierFailed || o.HeldReason != nil || o.PaymentID == nil {
		return nil
	}
	sys := Admin{ID: SystemActor, Via: Producer}
	limit := s.AutoRefundMax
	cur := s.Risk.withDefaults().Currency // the one pay currency; limit is in its smallest unit
	if limit > 0 && o.PayAmount.Currency == cur && o.PayAmount.Amount <= limit {
		refundDecisions.WithLabelValues("automatic").Inc()
		reason := fmt.Sprintf("%s; automatic refund (amount %d %s within the limit of %d %s)", why, o.PayAmount.Amount, cur, limit, cur)
		_, err := s.transitionFull(ctx, id, domain.Change{To: domain.StatusRefundPending, Actor: domain.ActorSystem,
			ActorID: SystemActor, Reason: reason}, nil, s.refundEvent(ctx, reason, domain.ActorSystem),
			func(before, after domain.Order) SaveExtras {
				return SaveExtras{Audit: s.audit(ctx, sys, "refund.automatic", "order", id.String(), reason,
					map[string]any{"status": before.Status, "amount": before.PayAmount},
					map[string]any{"status": after.Status, "limit": limit, "limit_currency": cur})}
			})
		return err
	}
	refundDecisions.WithLabelValues("needs_approval").Inc()
	reason := fmt.Sprintf("%s; refund needs a person's approval (amount %d IRR is above the automatic limit of %d IRR)",
		why, o.PayAmount.Amount, limit)
	ra := RefundApproval{ID: uuid.Must(uuid.NewV7()), Kind: ApprovalRefund, OrderID: id, RequestedBy: SystemActor, Reason: reason,
		Status: "pending", CreatedAt: s.now()}
	audit := s.audit(ctx, sys, "refund.requested", "order", id.String(), reason,
		map[string]any{"status": o.Status, "amount": o.PayAmount}, ra)
	err = s.Repo.CreateRefundApproval(ctx, ra, audit)
	if errors.Is(err, ErrDuplicate) {
		return nil // one is already waiting
	}
	return err
}

func (s *Service) refundEvent(ctx context.Context, reason string, actor domain.Actor) func(o domain.Order) ([]Event, error) {
	return func(o domain.Order) ([]Event, error) {
		if o.PaymentID == nil {
			return nil, apperr.BusinessRule(CodeNoPayment, "order has no payment to refund")
		}
		ev, err := s.event(ctx, o, "RefundRequested", map[string]any{
			"refund_ref": "refund-" + o.ID.String(), "order_id": o.ID, "payment_id": *o.PaymentID,
			"user_id": o.UserID, "amount": o.PayAmount, "reason": reason, "actor": actor,
		})
		return []Event{ev}, err
	}
}

// ---- holds and saga bookkeeping ------------------------------------------------------

// hold stops an order for a person: it records why (risk event + log +
// metric) and the order no longer moves on its own, is not dispatched,
// cancelled or refunded automatically.
func (s *Service) hold(ctx context.Context, id uuid.UUID, reason string, details map[string]any) error {
	ordersHeld.WithLabelValues(reason).Inc()
	var o domain.Order
	err := s.updateSaga(ctx, id, func(x *domain.Order) (bool, []Event, SaveExtras, error) {
		if x.HeldReason != nil {
			return false, nil, SaveExtras{}, nil
		}
		now := s.now()
		r := reason
		x.HeldReason, x.HeldAt = &r, &now
		o = *x
		return true, nil, SaveExtras{}, nil
	})
	if err != nil {
		return err
	}
	s.Log.ErrorContext(ctx, "order held for review", "reason", reason, "details", details)
	return s.Repo.RecordRisk(ctx, RiskEvent{Rule: "held_" + reason, UserID: &o.UserID, RecipientMSISDN: o.RecipientMSISDN,
		OrderID: &o.ID, Details: details, CreatedAt: s.now()})
}

// updateSaga changes saga bookkeeping with optimistic locking.
func (s *Service) updateSaga(ctx context.Context, id uuid.UUID,
	change func(o *domain.Order) (bool, []Event, SaveExtras, error)) error {
	for range 3 {
		o, err := s.Get(ctx, id, nil)
		if err != nil {
			return err
		}
		prev := o.Version
		ok, evs, x, err := change(&o)
		if err != nil || !ok {
			return err
		}
		o.Version, o.UpdatedAt = prev+1, s.now()
		err = s.Repo.SaveSaga(ctx, o, prev, evs, x)
		if errors.Is(err, ErrVersionConflict) {
			continue
		}
		return err
	}
	return apperr.New(http.StatusConflict, CodeConcurrentModification, "order changed concurrently, try again")
}

// ---- dispatcher ---------------------------------------------------------------------

// DispatchDue hands paid orders to provider-engine. The hand-over is
// idempotent per order at provider-engine, so repeating it after a crash or
// a lost answer never tops up twice.
func (s *Service) DispatchDue(ctx context.Context, limit int) (int, error) {
	ids, err := s.Repo.DueDispatch(ctx, s.now(), limit)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, id := range ids {
		ok, err := s.dispatch(ctx, id)
		if err != nil {
			s.Log.ErrorContext(ctx, "dispatch failed", "order_id", id, "error", err)
			continue
		}
		if ok {
			n++
		}
	}
	return n, nil
}

func (s *Service) dispatch(ctx context.Context, id uuid.UUID) (bool, error) {
	o, err := s.Get(ctx, id, nil)
	if err != nil {
		return false, err
	}
	if o.Status != domain.StatusPaid || o.HeldReason != nil {
		return false, nil
	}
	ctx = reqctx.WithCorrelationID(reqctx.WithOrderID(ctx, o.ID.String()), o.CorrelationID)
	so, err := s.Providers.Submit(ctx, SupplierRequest{OrderID: o.ID, ProductID: o.Product.ProductID,
		RecipientMSISDN: o.RecipientMSISDN, FaceValue: o.Product.FaceValue})
	if err != nil {
		return false, s.dispatchFailed(ctx, o, err)
	}
	if so.OrderID != o.ID || so.FaceValue != o.Product.FaceValue {
		sagaCritical.WithLabelValues("supplier_order_differs").Inc()
		return false, s.hold(ctx, o.ID, "supplier_order_mismatch", map[string]any{"supplier_order_id": so.ID})
	}
	_, err = s.transitionFull(ctx, o.ID, domain.Change{To: domain.StatusProcessing, Actor: domain.ActorSystem,
		SupplierOrderID: &so.ID, Reason: "handed to provider-engine"}, clearDispatch, s.processingEvent(ctx), nil)
	if err != nil {
		if apperr.From(err).Code == apperr.CodeInvalidTransition {
			return false, nil // an event moved it meanwhile
		}
		return false, err
	}
	return true, nil
}

// dispatchFailed: a definitive refusal (nothing was created at
// provider-engine) fails the order and applies the refund policy; anything
// else is retried later with the same request.
func (s *Service) dispatchFailed(ctx context.Context, o domain.Order, err error) error {
	ae := apperr.From(err)
	refused := ae.Status == http.StatusBadRequest || ae.Status == http.StatusUnprocessableEntity
	if ae.Code == "NO_PROVIDER_AVAILABLE" {
		refused = false // every supplier is down right now: wait
	}
	if ae.Status == http.StatusConflict {
		// provider-engine holds a different order under this order id:
		// something may already be on its way. A person looks.
		sagaCritical.WithLabelValues("supplier_order_conflict").Inc()
		return s.hold(ctx, o.ID, "supplier_order_mismatch", map[string]any{"code": ae.Code})
	}
	if refused {
		dispatchFailures.WithLabelValues("refused").Inc()
		why := "provider-engine refused the order before sending: " + ae.Code
		if _, err := s.transitionFull(ctx, o.ID, domain.Change{To: domain.StatusSupplierFailed, Actor: domain.ActorSystem, Reason: why},
			func(o *domain.Order) { clearDispatch(o); code := ae.Code; o.FailureReason = &code }, nil, nil); err != nil {
			return err
		}
		return s.applyRefundPolicy(ctx, o.ID, why)
	}
	dispatchFailures.WithLabelValues("transient").Inc()
	return s.updateSaga(ctx, o.ID, func(x *domain.Order) (bool, []Event, SaveExtras, error) {
		if x.Status != domain.StatusPaid {
			return false, nil, SaveExtras{}, nil
		}
		x.DispatchAttempts++
		next := s.now().Add(dispatchBackoff(x.DispatchAttempts))
		msg := err.Error()
		x.NextDispatchAt, x.DispatchError = &next, &msg
		return true, nil, SaveExtras{}, nil
	})
}

// dispatchBackoff: 10s, 20s, 40s … capped at 5 minutes.
func dispatchBackoff(attempts int) time.Duration {
	d := 10 * time.Second << min(attempts-1, 5)
	return min(d, 5*time.Minute)
}

// RunDispatcher hands paid orders over every interval until ctx ends.
func (s *Service) RunDispatcher(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		if _, err := s.DispatchDue(ctx, 50); err != nil && ctx.Err() == nil {
			s.Log.ErrorContext(ctx, "dispatcher failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
