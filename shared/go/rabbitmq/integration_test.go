//go:build integration

package rabbitmq_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	amqp "github.com/rabbitmq/amqp091-go"

	"github.com/siavashbnd/jslmport/shared/go/events"
	"github.com/siavashbnd/jslmport/shared/go/internal/testinfra"
	"github.com/siavashbnd/jslmport/shared/go/outbox"
	"github.com/siavashbnd/jslmport/shared/go/pgxutil"
	"github.com/siavashbnd/jslmport/shared/go/rabbitmq"
)

// Outbox row -> relay -> RabbitMQ (confirms) -> consumer -> processed_events,
// including duplicate delivery, retry and DLQ.
func TestOutboxRelayAndIdempotentConsumer(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	pool := testinfra.Postgres(t, outbox.Schema, rabbitmq.ProcessedEventsSchema,
		`CREATE TABLE handled (event_id uuid PRIMARY KEY, n int NOT NULL DEFAULT 1)`)
	conn := rabbitmq.NewConn(testinfra.RabbitMQ(t))
	defer conn.Close()

	var mu sync.Mutex
	seen := map[string]int{}
	var failOnce atomic.Bool
	failOnce.Store(true)

	cons := &rabbitmq.Consumer{
		Conn: conn, DB: pool,
		Queue: rabbitmq.QueueSpec{Name: "test.order", RoutingKeys: []string{"payment.#"}, RetryDelay: 200 * time.Millisecond},
		Handler: func(ctx context.Context, tx pgx.Tx, env events.Envelope) error {
			if env.EventType == "Poison" {
				return rabbitmq.PermanentError{Err: errors.New("cannot handle")}
			}
			if env.EventType == "Flaky" && failOnce.CompareAndSwap(true, false) {
				return errors.New("transient")
			}
			if _, err := tx.Exec(ctx, `INSERT INTO handled (event_id) VALUES ($1) ON CONFLICT (event_id) DO UPDATE SET n = handled.n + 1`, env.EventID); err != nil {
				return err
			}
			mu.Lock()
			seen[env.EventType]++
			mu.Unlock()
			return nil
		},
	}
	go func() { _ = cons.Run(ctx) }()

	// Wait until the queue exists before publishing.
	waitFor(t, func() bool { return queueExists(conn, "test.order") })

	// Write three events through the outbox in a business transaction.
	envs := map[string]events.Envelope{}
	for _, typ := range []string{"PaymentSucceeded", "Flaky", "Poison"} {
		env, err := events.New(ctx, "payment-service", typ, 1, "pay-1", map[string]any{"amount": 1000, "currency": "IRR"})
		if err != nil {
			t.Fatal(err)
		}
		envs[typ] = env
		if err := pgxutil.WithTx(ctx, pool, func(tx pgx.Tx) error {
			return outbox.Insert(ctx, tx, events.RoutingKey("payment", typ), env)
		}); err != nil {
			t.Fatal(err)
		}
	}

	relay := &outbox.Relay{DB: pool, Publisher: &rabbitmq.Publisher{Conn: conn}}
	n, err := relay.RelayOnce(ctx)
	if err != nil || n != 3 {
		t.Fatalf("relay published %d, err %v", n, err)
	}
	var pending int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE published_at IS NULL`).Scan(&pending)
	if pending != 0 {
		t.Fatalf("%d rows still pending", pending)
	}

	waitFor(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return seen["PaymentSucceeded"] == 1 && seen["Flaky"] == 1
	})

	// Duplicate delivery of an already processed event must have no effect.
	body, _ := json.Marshal(envs["PaymentSucceeded"])
	if err := (&rabbitmq.Publisher{Conn: conn}).Publish(ctx, outbox.Message{
		ID: envs["PaymentSucceeded"].EventID.String(), RoutingKey: "payment.payment_succeeded", EventType: "PaymentSucceeded", Body: body,
	}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Second)
	var times int
	_ = pool.QueryRow(ctx, `SELECT n FROM handled WHERE event_id = $1`, envs["PaymentSucceeded"].EventID).Scan(&times)
	if times != 1 {
		t.Fatalf("duplicate event handled %d times", times)
	}

	// The poison message ends up in the DLQ and is NOT marked processed.
	waitFor(t, func() bool { return queueDepth(conn, "test.order.dlq") == 1 })
	var processed int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM processed_events WHERE event_id = $1`, envs["Poison"].EventID).Scan(&processed)
	if processed != 0 {
		t.Fatal("poison event recorded as processed")
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met in time")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func inspect(conn *rabbitmq.Conn, q string) (amqp.Queue, error) {
	c, err := conn.Get()
	if err != nil {
		return amqp.Queue{}, err
	}
	ch, err := c.Channel()
	if err != nil {
		return amqp.Queue{}, err
	}
	defer ch.Close()
	return ch.QueueDeclarePassive(q, true, false, false, false, amqp.Table{"x-queue-type": "quorum"})
}

func queueExists(conn *rabbitmq.Conn, q string) bool { _, err := inspect(conn, q); return err == nil }
func queueDepth(conn *rabbitmq.Conn, q string) int {
	info, err := inspect(conn, q)
	if err != nil {
		return -1
	}
	return info.Messages
}
