package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/google/uuid"

	"github.com/siavashbnd/jslmport/services/order-service/internal/domain"
	"github.com/siavashbnd/jslmport/shared/go/apperr"
)

// Retry (admin) sends a definitively failed top-up again: SupplierFailed →
// Processing, then provider-engine's retry. The order moves first, so a
// concurrent refund approval and a retry cannot both win (optimistic lock);
// a pending refund request must be rejected before retrying.
//
// bearer is the admin panel's own token: provider-engine checks that the
// caller is an admin, and order-service's account cannot retry by itself.
// If provider-engine does not answer, the order stays Processing with
// RetryPending and the admin repeats the call (same retry number, so the
// same idempotency key: never two retries).
func (s *Service) Retry(ctx context.Context, id uuid.UUID, a Admin, reason, bearer string) (domain.Order, error) {
	o, err := s.Get(ctx, id, nil)
	if err != nil {
		return domain.Order{}, err
	}
	if o.HeldReason != nil {
		return domain.Order{}, apperr.New(http.StatusConflict, CodeOrderHeld, "the order is held for review").
			WithDetails(map[string]any{"reason": *o.HeldReason})
	}
	switch {
	case o.Status == domain.StatusSupplierFailed:
		ra, err := s.Repo.PendingRefundApproval(ctx, id)
		if err != nil {
			return domain.Order{}, err
		}
		if ra != nil {
			return domain.Order{}, apperr.New(http.StatusConflict, CodeRefundApprovalOpen,
				"a refund request is waiting for approval: reject it before retrying").
				WithDetails(map[string]any{"refund_request_id": ra.ID})
		}
		o, err = s.transitionFull(ctx, id, domain.Change{To: domain.StatusProcessing, Actor: domain.ActorAdmin, ActorID: a.ID, Reason: reason},
			func(o *domain.Order) { o.RetryPending, o.RetryCount, o.FailureReason = true, o.RetryCount+1, nil },
			s.processingEvent(ctx), s.auditStatus(ctx, a, "order.retry", id, reason))
		if err != nil {
			return domain.Order{}, err
		}
	case o.Status == domain.StatusProcessing && o.RetryPending:
		// The previous call did not reach provider-engine: send it again.
	default:
		return domain.Order{}, apperr.InvalidTransition(string(o.Status), string(domain.StatusProcessing)).
			WithDetails(map[string]any{"from": o.Status, "to": domain.StatusProcessing})
	}

	var so *SupplierOrder
	key := fmt.Sprintf("order-retry-%s-%d", o.ID, o.RetryCount)
	if o.ProviderRequestID != nil {
		so, err = s.Providers.Retry(ctx, bearer, *o.ProviderRequestID, key, a.ID, reason)
	} else {
		// It was refused before anything was created: submit it again.
		so, err = s.Providers.Submit(ctx, SupplierRequest{OrderID: o.ID, ProductID: o.Product.ProductID,
			RecipientMSISDN: o.RecipientMSISDN, FaceValue: o.Product.FaceValue, IdempotencyKey: key})
	}
	if err != nil {
		return s.retryFailed(ctx, o, err)
	}
	var out domain.Order
	err = s.updateSaga(ctx, id, func(x *domain.Order) (bool, []Event, SaveExtras, error) {
		x.RetryPending = false
		if x.ProviderRequestID == nil {
			x.ProviderRequestID = &so.ID
		}
		out = *x
		return true, nil, SaveExtras{}, nil
	})
	return out, err
}

func (s *Service) retryFailed(ctx context.Context, o domain.Order, err error) (domain.Order, error) {
	ae := apperr.From(err)
	switch ae.Status {
	case http.StatusBadRequest, http.StatusForbidden, http.StatusUnprocessableEntity:
		// Definitely not accepted: back to SupplierFailed.
		why := "retry refused by provider-engine: " + ae.Code
		if _, terr := s.transitionFull(ctx, o.ID, domain.Change{To: domain.StatusSupplierFailed, Actor: domain.ActorSystem, Reason: why},
			func(o *domain.Order) { o.RetryPending = false; code := ae.Code; o.FailureReason = &code }, nil, nil); terr != nil {
			return domain.Order{}, errors.Join(err, terr)
		}
		return domain.Order{}, err
	case http.StatusConflict:
		// provider-engine says a request may still top up: the order stays
		// Processing and waits for provider-engine's final answer.
		_ = s.updateSaga(ctx, o.ID, func(x *domain.Order) (bool, []Event, SaveExtras, error) {
			x.RetryPending = false
			return true, nil, SaveExtras{}, nil
		})
		return domain.Order{}, err
	default:
		s.Log.ErrorContext(ctx, "retry not confirmed by provider-engine", "error", err)
		return domain.Order{}, apperr.New(http.StatusServiceUnavailable, CodeRetryNotConfirmed,
			"provider-engine did not confirm the retry; the order stays Processing: call retry again").Wrap(err)
	}
}
