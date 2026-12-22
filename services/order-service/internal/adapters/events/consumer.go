// Package events consumes the platform events that drive the order saga
// (ADR-0013): payment results, refund results and supplier results.
package events

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"github.com/siavashbnd/jslmport/services/order-service/internal/app"
	"github.com/siavashbnd/jslmport/shared/go/events"
	"github.com/siavashbnd/jslmport/shared/go/rabbitmq"
)

// Queue is order-service's consumer queue.
var Queue = rabbitmq.QueueSpec{
	Name: "order-service.events",
	RoutingKeys: []string{
		events.RoutingKey("payment", "PaymentSucceeded"),
		events.RoutingKey("payment", "PaymentFailed"),
		events.RoutingKey("payment", "PaymentHeldForReview"),
		events.RoutingKey("payment", "RefundCompleted"),
		events.RoutingKey("provider", "SupplierOrderCreated"),
		events.RoutingKey("provider", "SupplierOrderUnderReview"),
		events.RoutingKey("provider", "SupplierOrderSucceeded"),
		events.RoutingKey("provider", "SupplierOrderFailed"),
	},
}

// Handler applies each event to its order inside the consumer's
// transaction, so the order change and processed_events commit together:
// a redelivered event has no second effect. Events from the wrong producer
// or for an unknown order are dead-lettered, never acted on.
func Handler(svc *app.Service) rabbitmq.Handler {
	return func(ctx context.Context, _ pgx.Tx, env events.Envelope) error {
		err := svc.HandleEvent(ctx, env)
		if errors.Is(err, app.ErrForeignEvent) {
			return rabbitmq.PermanentError{Err: err}
		}
		return err
	}
}
