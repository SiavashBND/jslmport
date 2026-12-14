// Package events consumes the platform events payment-service acts on.
package events

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/siavashbnd/jslmport/services/payment-service/internal/app"
	"github.com/siavashbnd/jslmport/shared/go/events"
	"github.com/siavashbnd/jslmport/shared/go/rabbitmq"
)

// Queue is payment-service's consumer queue.
var Queue = rabbitmq.QueueSpec{
	Name:        "payment-service.events",
	RoutingKeys: []string{events.RoutingKey("order", "RefundRequested")},
}

// Handler queues refunds requested by order-service. It only records the
// request (in the event's transaction); the refund worker talks to the bank.
func Handler(svc *app.Service) rabbitmq.Handler {
	return func(ctx context.Context, _ pgx.Tx, env events.Envelope) error {
		if env.EventType != "RefundRequested" {
			return nil // not ours: acknowledged and ignored
		}
		if env.Producer != "order-service" {
			return rabbitmq.PermanentError{Err: fmt.Errorf("RefundRequested from unexpected producer %q", env.Producer)}
		}
		var req app.RefundRequest
		if err := json.Unmarshal(env.Payload, &req); err != nil {
			return rabbitmq.PermanentError{Err: fmt.Errorf("decode RefundRequested: %w", err)}
		}
		_, err := svc.QueueRefund(ctx, req)
		if errors.Is(err, app.ErrRefundRejected) {
			return rabbitmq.PermanentError{Err: err}
		}
		return err
	}
}
