// Package outbox implements the Transactional Outbox pattern: events are
// written to the service's own `outbox` table in the same DB transaction as
// the state change, and a relay publishes them to RabbitMQ afterwards.
package outbox

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/siavashbnd/jslmport/shared/go/events"
	"github.com/siavashbnd/jslmport/shared/go/pgxutil"
)

// Schema is the DDL each service copies into its own migrations.
const Schema = `
CREATE TABLE IF NOT EXISTS outbox (
    id           uuid        PRIMARY KEY,
    aggregate_id text        NOT NULL,
    event_type   text        NOT NULL,
    routing_key  text        NOT NULL,
    payload      jsonb       NOT NULL,
    created_at   timestamptz NOT NULL DEFAULT now(),
    published_at timestamptz,
    attempts     int         NOT NULL DEFAULT 0,
    last_error   text
);
CREATE INDEX IF NOT EXISTS outbox_unpublished_idx ON outbox (created_at) WHERE published_at IS NULL;
`

// Insert stores env in the outbox using tx — call it inside the same
// transaction that changes the aggregate. payload holds the full envelope.
func Insert(ctx context.Context, tx pgxutil.DBTX, routingKey string, env events.Envelope) error {
	if err := env.Validate(); err != nil {
		return fmt.Errorf("outbox: invalid envelope: %w", err)
	}
	body, err := json.Marshal(env)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO outbox (id, aggregate_id, event_type, routing_key, payload, created_at)
		VALUES ($1, $2, $3, $4, $5, $6)`,
		env.EventID, env.AggregateID, env.EventType, routingKey, body, env.OccurredAt)
	return err
}

// Message is what the relay hands to a Publisher.
type Message struct {
	ID          string
	RoutingKey  string
	EventType   string
	Body        []byte // JSON envelope
	TraceParent string
}

// Publisher publishes one message and returns only once the broker confirmed it.
type Publisher interface {
	Publish(ctx context.Context, m Message) error
}

var (
	pendingGauge = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "outbox_pending", Help: "Outbox rows not yet published.",
	})
	publishedTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "outbox_published_total", Help: "Outbox publish attempts by result.",
	}, []string{"result"})
)

// Relay polls the outbox and publishes unpublished rows in order.
type Relay struct {
	DB        pgxutil.TxBeginner
	Publisher Publisher
	Logger    *slog.Logger
	Interval  time.Duration // default 500ms
	BatchSize int           // default 100
}

// Run polls until ctx is cancelled.
func (r *Relay) Run(ctx context.Context) {
	if r.Interval == 0 {
		r.Interval = 500 * time.Millisecond
	}
	if r.BatchSize == 0 {
		r.BatchSize = 100
	}
	if r.Logger == nil {
		r.Logger = slog.Default()
	}
	t := time.NewTicker(r.Interval)
	defer t.Stop()
	for {
		for {
			n, err := r.RelayOnce(ctx)
			if err != nil && ctx.Err() == nil {
				r.Logger.ErrorContext(ctx, "outbox relay failed", "error", err)
			}
			if err != nil || n < r.BatchSize {
				break // drain full batches immediately, otherwise wait
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// RelayOnce publishes up to BatchSize rows; it returns how many were published.
// Rows are locked with FOR UPDATE SKIP LOCKED so several replicas can run.
func (r *Relay) RelayOnce(ctx context.Context) (int, error) {
	batch := r.BatchSize
	if batch == 0 {
		batch = 100
	}
	published := 0
	err := pgxutil.WithTx(ctx, r.DB, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, routing_key, event_type, payload
			  FROM outbox
			 WHERE published_at IS NULL
			 ORDER BY created_at, id
			 LIMIT $1
			 FOR UPDATE SKIP LOCKED`, batch)
		if err != nil {
			return err
		}
		var msgs []Message
		for rows.Next() {
			var m Message
			if err := rows.Scan(&m.ID, &m.RoutingKey, &m.EventType, &m.Body); err != nil {
				rows.Close()
				return err
			}
			var env struct {
				TraceParent string `json:"trace_parent"`
			}
			_ = json.Unmarshal(m.Body, &env)
			m.TraceParent = env.TraceParent
			msgs = append(msgs, m)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, m := range msgs {
			if err := r.Publisher.Publish(ctx, m); err != nil {
				publishedTotal.WithLabelValues("error").Inc()
				// Record the failure and stop: preserving order matters more than throughput.
				_, _ = tx.Exec(ctx, `UPDATE outbox SET attempts = attempts + 1, last_error = $2 WHERE id = $1`, m.ID, err.Error())
				return nil
			}
			if _, err := tx.Exec(ctx, `UPDATE outbox SET published_at = now(), attempts = attempts + 1, last_error = NULL WHERE id = $1`, m.ID); err != nil {
				return err
			}
			publishedTotal.WithLabelValues("ok").Inc()
			published++
		}
		var pending int64
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE published_at IS NULL`).Scan(&pending); err == nil {
			pendingGauge.Set(float64(pending - int64(published)))
		}
		return nil
	})
	return published, err
}
