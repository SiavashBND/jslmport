package rabbitmq

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	amqp "github.com/rabbitmq/amqp091-go"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/siavashbnd/jslmport/shared/go/events"
	"github.com/siavashbnd/jslmport/shared/go/otelx"
	"github.com/siavashbnd/jslmport/shared/go/pgxutil"
)

// ProcessedEventsSchema is the DDL each consuming service copies into its migrations.
const ProcessedEventsSchema = `
CREATE TABLE IF NOT EXISTS processed_events (
    event_id     uuid        PRIMARY KEY,
    event_type   text        NOT NULL,
    consumer     text        NOT NULL,
    processed_at timestamptz NOT NULL DEFAULT now()
);
`

// Handler processes one event inside the transaction that also records it
// in processed_events. Returning an error rolls both back. ctx carries the
// transaction (pgxutil.ContextWithTx), so repositories that use
// pgxutil.WithTx / pgxutil.DB join it.
type Handler func(ctx context.Context, tx pgx.Tx, env events.Envelope) error

// PermanentError marks a failure that retries cannot fix; the message goes
// straight to the DLQ.
type PermanentError struct{ Err error }

func (e PermanentError) Error() string { return "permanent: " + e.Err.Error() }
func (e PermanentError) Unwrap() error { return e.Err }

const retryHeader = "x-retry-count"

var (
	consumedTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "events_consumed_total", Help: "Consumed events by queue, type and result.",
	}, []string{"queue", "event_type", "result"})
	retriesTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "retries_total", Help: "Retries scheduled, by component.",
	}, []string{"component"})
)

// Consumer consumes a queue with at-least-once delivery and exactly-once
// processing per event_id (deduplicated through processed_events).
type Consumer struct {
	Conn       *Conn
	DB         pgxutil.TxBeginner
	Queue      QueueSpec
	Name       string // consumer name stored in processed_events; defaults to queue name
	Handler    Handler
	Logger     *slog.Logger
	MaxRetries int // default 3
	Prefetch   int // default 16
}

// Run consumes until ctx is cancelled, reconnecting on connection loss.
func (c *Consumer) Run(ctx context.Context) error {
	if c.MaxRetries == 0 {
		c.MaxRetries = 3
	}
	if c.Prefetch == 0 {
		c.Prefetch = 16
	}
	if c.Name == "" {
		c.Name = c.Queue.Name
	}
	if c.Logger == nil {
		c.Logger = slog.Default()
	}
	for {
		err := c.consume(ctx)
		if ctx.Err() != nil {
			return nil
		}
		c.Logger.Error("consumer stopped, reconnecting", "queue", c.Queue.Name, "error", err)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(2 * time.Second):
		}
	}
}

func (c *Consumer) consume(ctx context.Context) error {
	conn, err := c.Conn.Get()
	if err != nil {
		return err
	}
	ch, err := conn.Channel()
	if err != nil {
		return err
	}
	defer ch.Close()
	if err := DeclareQueue(ch, c.Queue); err != nil {
		return err
	}
	// Confirm mode so retry/DLQ copies are acknowledged by the broker before
	// the original delivery is acked.
	if err := ch.Confirm(false); err != nil {
		return err
	}
	if err := ch.Qos(c.Prefetch, 0, false); err != nil {
		return err
	}
	deliveries, err := ch.ConsumeWithContext(ctx, c.Queue.Name, c.Name, false, false, false, false, nil)
	if err != nil {
		return err
	}
	closed := ch.NotifyClose(make(chan *amqp.Error, 1))
	for {
		select {
		case <-ctx.Done():
			return nil
		case e := <-closed:
			return fmt.Errorf("channel closed: %w", e)
		case d, ok := <-deliveries:
			if !ok {
				return fmt.Errorf("delivery channel closed")
			}
			c.handle(ctx, ch, d)
		}
	}
}

func (c *Consumer) handle(ctx context.Context, ch *amqp.Channel, d amqp.Delivery) {
	var env events.Envelope
	if err := json.Unmarshal(d.Body, &env); err != nil || env.Validate() != nil {
		c.Logger.Error("invalid event envelope, sending to DLQ", "queue", c.Queue.Name, "message_id", d.MessageId)
		c.deadLetter(ctx, ch, d, "invalid envelope")
		return
	}
	ctx = env.Context(ctx)
	ctx, span := otelx.Tracer("rabbitmq").Start(ctx, "consume "+env.EventType,
		trace.WithSpanKind(trace.SpanKindConsumer),
		trace.WithAttributes(
			attribute.String("messaging.system", "rabbitmq"),
			attribute.String("messaging.destination.name", c.Queue.Name),
			attribute.String("messaging.message.id", env.EventID.String()),
			attribute.String("correlation_id", env.CorrelationID),
		))
	defer span.End()

	duplicate := false
	err := pgxutil.WithTx(ctx, c.DB, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `INSERT INTO processed_events (event_id, event_type, consumer) VALUES ($1, $2, $3) ON CONFLICT DO NOTHING`,
			env.EventID, env.EventType, c.Name)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			duplicate = true
			return nil
		}
		return c.Handler(pgxutil.ContextWithTx(ctx, tx), tx, env)
	})
	log := c.Logger.With("queue", c.Queue.Name, "event_type", env.EventType, "event_id", env.EventID.String())
	switch {
	case err == nil && duplicate:
		consumedTotal.WithLabelValues(c.Queue.Name, env.EventType, "duplicate").Inc()
		log.InfoContext(ctx, "duplicate event skipped")
		_ = d.Ack(false)
	case err == nil:
		consumedTotal.WithLabelValues(c.Queue.Name, env.EventType, "ok").Inc()
		log.DebugContext(ctx, "event processed")
		_ = d.Ack(false)
	default:
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		attempt := retryCount(d) + 1
		var perm PermanentError
		if asPermanent(err, &perm) || attempt > c.MaxRetries {
			consumedTotal.WithLabelValues(c.Queue.Name, env.EventType, "dead_lettered").Inc()
			log.ErrorContext(ctx, "event failed permanently, sending to DLQ", "error", err, "attempt", attempt)
			c.deadLetter(ctx, ch, d, err.Error())
			return
		}
		consumedTotal.WithLabelValues(c.Queue.Name, env.EventType, "retry").Inc()
		retriesTotal.WithLabelValues("consumer").Inc()
		log.WarnContext(ctx, "event failed, scheduling retry", "error", err, "attempt", attempt)
		c.republish(ctx, ch, d, c.Queue.Name+".retry", attempt, "")
	}
}

func asPermanent(err error, target *PermanentError) bool {
	return errors.As(err, target)
}

func retryCount(d amqp.Delivery) int {
	switch v := d.Headers[retryHeader].(type) {
	case int32:
		return int(v)
	case int64:
		return int(v)
	case int:
		return v
	}
	return 0
}

func (c *Consumer) deadLetter(ctx context.Context, ch *amqp.Channel, d amqp.Delivery, reason string) {
	c.republish(ctx, ch, d, c.Queue.Name+".dlq", retryCount(d), reason)
}

// republish copies d to queue via the default exchange, then acks d. If the
// copy fails, d is nacked with requeue so it is never lost.
func (c *Consumer) republish(ctx context.Context, ch *amqp.Channel, d amqp.Delivery, queue string, attempt int, reason string) {
	headers := amqp.Table{}
	for k, v := range d.Headers {
		headers[k] = v
	}
	headers[retryHeader] = int32(min(attempt, 1<<20)) //nolint:gosec // bounded above
	if reason != "" {
		if len(reason) > 512 {
			reason = reason[:512]
		}
		headers["x-failure-reason"] = reason
	}
	pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	conf, err := ch.PublishWithDeferredConfirmWithContext(pctx, "", queue, false, false, amqp.Publishing{
		ContentType: d.ContentType, DeliveryMode: amqp.Persistent, MessageId: d.MessageId,
		Type: d.Type, Timestamp: d.Timestamp, Headers: headers, Body: d.Body,
	})
	if err == nil {
		var ok bool
		if ok, err = conf.WaitContext(pctx); err == nil && !ok {
			err = fmt.Errorf("broker nacked republish")
		}
	}
	if err != nil {
		c.Logger.ErrorContext(ctx, "republish failed, requeueing", "queue", queue, "error", err)
		_ = d.Nack(false, true)
		return
	}
	_ = d.Ack(false)
}
