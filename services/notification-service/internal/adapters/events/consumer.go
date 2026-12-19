// Package events consumes the events that call for an SMS to the buyer.
package events

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"github.com/siavashbnd/jslmport/services/notification-service/internal/app"
	"github.com/siavashbnd/jslmport/shared/go/events"
	"github.com/siavashbnd/jslmport/shared/go/rabbitmq"
)

// Queue is notification-service's consumer queue.
var Queue = rabbitmq.QueueSpec{
	Name: "notification-service.events",
	RoutingKeys: []string{
		events.RoutingKey("payment", "PaymentSucceeded"),
		events.RoutingKey("payment", "PaymentFailed"),
		events.RoutingKey("payment", "RefundCompleted"),
		events.RoutingKey("order", "OrderCompleted"),
		events.RoutingKey("order", "RefundRequested"),
		events.RoutingKey("provider", "SupplierOrderUnderReview"),
	},
}

// Handler queues the notification inside the consumer's transaction, so the
// queued row and processed_events commit together. Foreign events go to the DLQ.
func Handler(svc *app.Service) rabbitmq.Handler {
	return func(ctx context.Context, _ pgx.Tx, env events.Envelope) error {
		err := svc.HandleEvent(ctx, env)
		if errors.Is(err, app.ErrForeignEvent) {
			return rabbitmq.PermanentError{Err: err}
		}
		return err
	}
}
