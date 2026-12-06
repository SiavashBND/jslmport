// Package events defines the standard event envelope published on the
// platform.events topic exchange (JSON Schema: contracts/events/envelope.json).
package events

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"

	"github.com/siavashbnd/jslmport/shared/go/otelx"
	"github.com/siavashbnd/jslmport/shared/go/reqctx"
)

// Exchange is the single topic exchange for domain events.
const Exchange = "platform.events"

type Envelope struct {
	EventID       uuid.UUID       `json:"event_id"`
	EventType     string          `json:"event_type"`
	EventVersion  int             `json:"event_version"`
	OccurredAt    time.Time       `json:"occurred_at"`
	Producer      string          `json:"producer"`
	CorrelationID string          `json:"correlation_id"`
	TraceParent   string          `json:"trace_parent,omitempty"`
	AggregateID   string          `json:"aggregate_id"`
	Payload       json.RawMessage `json:"payload"`
}

// New builds an envelope, taking correlation id and traceparent from ctx.
// When ctx has no correlation id, the aggregate id is used.
func New(ctx context.Context, producer, eventType string, version int, aggregateID string, payload any) (Envelope, error) {
	p, err := json.Marshal(payload)
	if err != nil {
		return Envelope{}, fmt.Errorf("marshal payload: %w", err)
	}
	cid := reqctx.CorrelationID(ctx)
	if cid == "" {
		cid = aggregateID
	}
	e := Envelope{
		EventID:       uuid.New(),
		EventType:     eventType,
		EventVersion:  version,
		OccurredAt:    time.Now().UTC().Truncate(time.Microsecond),
		Producer:      producer,
		CorrelationID: cid,
		TraceParent:   otelx.TraceParent(ctx),
		AggregateID:   aggregateID,
		Payload:       p,
	}
	return e, e.Validate()
}

// Validate checks the required envelope fields.
func (e Envelope) Validate() error {
	var errs []error
	if e.EventID == uuid.Nil {
		errs = append(errs, errors.New("event_id is required"))
	}
	if e.EventType == "" {
		errs = append(errs, errors.New("event_type is required"))
	}
	if e.EventVersion < 1 {
		errs = append(errs, errors.New("event_version must be >= 1"))
	}
	if e.Producer == "" {
		errs = append(errs, errors.New("producer is required"))
	}
	if e.AggregateID == "" {
		errs = append(errs, errors.New("aggregate_id is required"))
	}
	if e.OccurredAt.IsZero() {
		errs = append(errs, errors.New("occurred_at is required"))
	}
	if len(e.Payload) == 0 || !json.Valid(e.Payload) {
		errs = append(errs, errors.New("payload must be valid JSON"))
	}
	return errors.Join(errs...)
}

// Context returns ctx enriched with the envelope's correlation id and remote
// trace parent, so consumer work continues the producer's trace.
func (e Envelope) Context(ctx context.Context) context.Context {
	ctx = reqctx.WithCorrelationID(ctx, e.CorrelationID)
	return otelx.ContextWithTraceParent(ctx, e.TraceParent)
}

// RoutingKey builds "<service>.<snake_event>", e.g. ("payment",
// "PaymentSucceeded") -> "payment.payment_succeeded".
func RoutingKey(service, eventType string) string {
	var b strings.Builder
	for i, r := range eventType {
		if unicode.IsUpper(r) {
			if i > 0 {
				b.WriteByte('_')
			}
			r = unicode.ToLower(r)
		}
		b.WriteRune(r)
	}
	return service + "." + b.String()
}
