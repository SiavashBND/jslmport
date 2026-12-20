// Package postgres implements app.Repository on the orders database.
package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/siavashbnd/jslmport/services/order-service/internal/app"
	"github.com/siavashbnd/jslmport/services/order-service/internal/domain"
	"github.com/siavashbnd/jslmport/shared/go/outbox"
	"github.com/siavashbnd/jslmport/shared/go/pgxutil"
)

type Repo struct{ pool *pgxpool.Pool }

func New(pool *pgxpool.Pool) *Repo { return &Repo{pool: pool} }

var _ app.Repository = (*Repo)(nil)

const baseCols = `id, order_no, user_id, status, product_snapshot, price_snapshot, recipient_msisdn,
	pay_amount, pay_currency, payment_id, provider_request_id, failure_reason, correlation_id,
	idempotency_key, version, created_at, updated_at`

const orderCols = baseCols + `, held_reason, held_at, supplier_review, supplier_review_at,
	dispatch_attempts, next_dispatch_at, dispatch_error, retry_pending, retry_count`

func scanOrder(row pgx.Row) (domain.Order, error) {
	var o domain.Order
	var product, price []byte
	var status string
	err := row.Scan(&o.ID, &o.OrderNo, &o.UserID, &status, &product, &price, &o.RecipientMSISDN,
		&o.PayAmount.Amount, &o.PayAmount.Currency, &o.PaymentID, &o.ProviderRequestID, &o.FailureReason,
		&o.CorrelationID, &o.IdempotencyKey, &o.Version, &o.CreatedAt, &o.UpdatedAt,
		&o.HeldReason, &o.HeldAt, &o.SupplierReview, &o.SupplierReviewAt,
		&o.DispatchAttempts, &o.NextDispatchAt, &o.DispatchError, &o.RetryPending, &o.RetryCount)
	if err != nil {
		return o, err
	}
	o.Status = domain.Status(status)
	if err := json.Unmarshal(product, &o.Product); err != nil {
		return o, err
	}
	return o, json.Unmarshal(price, &o.Price)
}

func (r *Repo) NextOrderSeq(ctx context.Context) (int64, error) {
	var n int64
	err := r.pool.QueryRow(ctx, `SELECT nextval('order_no_seq')`).Scan(&n)
	return n, err
}

func (r *Repo) Create(ctx context.Context, o domain.Order, h domain.StatusChange, evs []app.Event, guard app.RiskGuard) error {
	product, err := json.Marshal(o.Product)
	if err != nil {
		return err
	}
	price, err := json.Marshal(o.Price)
	if err != nil {
		return err
	}
	err = pgxutil.WithTx(ctx, r.pool, func(tx pgx.Tx) error {
		// Serialise orders of one user and of one recipient number, then
		// judge the limits on committed data: parallel requests cannot pass
		// a cap together. Users are always locked before numbers (no deadlock).
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('order-user:' || $1::text, 0)),
			pg_advisory_xact_lock(hashtextextended('order-msisdn:' || $2::text, 0))`, o.UserID, o.RecipientMSISDN); err != nil {
			return err
		}
		st, err := riskStats(ctx, tx, guard.Query)
		if err != nil {
			return err
		}
		if err := guard.Check(st); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO orders (`+baseCols+`)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17)`,
			o.ID, o.OrderNo, o.UserID, string(o.Status), product, price, o.RecipientMSISDN,
			o.PayAmount.Amount, o.PayAmount.Currency, o.PaymentID, o.ProviderRequestID, o.FailureReason,
			o.CorrelationID, o.IdempotencyKey, o.Version, o.CreatedAt, o.UpdatedAt); err != nil {
			return err
		}
		return writeHistoryAndEvents(ctx, tx, h, evs)
	})
	if pgxutil.IsUniqueViolation(err) {
		return app.ErrDuplicate
	}
	return err
}

func writeHistoryAndEvents(ctx context.Context, tx pgx.Tx, h domain.StatusChange, evs []app.Event) error {
	var from *string
	if h.From != nil {
		f := string(*h.From)
		from = &f
	}
	if _, err := tx.Exec(ctx, `INSERT INTO order_status_history (order_id, from_status, to_status, reason, actor, actor_id, created_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7)`, h.OrderID, from, string(h.To), h.Reason, string(h.Actor), h.ActorID, h.CreatedAt); err != nil {
		return err
	}
	for _, e := range evs {
		if err := outbox.Insert(ctx, tx, e.RoutingKey, e.Envelope); err != nil {
			return err
		}
	}
	return nil
}

func (r *Repo) Get(ctx context.Context, id uuid.UUID) (*domain.Order, error) {
	// Inside an event handler this reads the handler's own transaction.
	o, err := scanOrder(pgxutil.DB(ctx, r.pool).QueryRow(ctx, `SELECT `+orderCols+` FROM orders WHERE id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &o, nil
}

func (r *Repo) Save(ctx context.Context, o domain.Order, prevVersion int, h domain.StatusChange, evs []app.Event, x app.SaveExtras) error {
	return pgxutil.WithTx(ctx, r.pool, func(tx pgx.Tx) error {
		if err := updateOrder(ctx, tx, o, prevVersion); err != nil {
			return err
		}
		if x.Approval != nil {
			if err := decideApproval(ctx, tx, *x.Approval); err != nil {
				return err
			}
		}
		if x.Audit != nil {
			if err := appendAudit(ctx, tx, x.Audit); err != nil {
				return err
			}
		}
		return writeHistoryAndEvents(ctx, tx, h, evs)
	})
}

// SaveSaga stores bookkeeping that is not a status change (no history row).
func (r *Repo) SaveSaga(ctx context.Context, o domain.Order, prevVersion int, evs []app.Event, x app.SaveExtras) error {
	return pgxutil.WithTx(ctx, r.pool, func(tx pgx.Tx) error {
		if err := updateOrder(ctx, tx, o, prevVersion); err != nil {
			return err
		}
		if x.Approval != nil {
			if err := decideApproval(ctx, tx, *x.Approval); err != nil {
				return err
			}
		}
		if x.Audit != nil {
			if err := appendAudit(ctx, tx, x.Audit); err != nil {
				return err
			}
		}
		for _, e := range evs {
			if err := outbox.Insert(ctx, tx, e.RoutingKey, e.Envelope); err != nil {
				return err
			}
		}
		return nil
	})
}

func updateOrder(ctx context.Context, tx pgx.Tx, o domain.Order, prevVersion int) error {
	tag, err := tx.Exec(ctx, `UPDATE orders SET status = $3, payment_id = $4, provider_request_id = $5,
		failure_reason = $6, version = $7, updated_at = $8,
		held_reason = $9, held_at = $10, supplier_review = $11, supplier_review_at = $12,
		dispatch_attempts = $13, next_dispatch_at = $14, dispatch_error = $15, retry_pending = $16, retry_count = $17
		WHERE id = $1 AND version = $2`,
		o.ID, prevVersion, string(o.Status), o.PaymentID, o.ProviderRequestID, o.FailureReason, o.Version, o.UpdatedAt,
		o.HeldReason, o.HeldAt, o.SupplierReview, o.SupplierReviewAt,
		o.DispatchAttempts, o.NextDispatchAt, o.DispatchError, o.RetryPending, o.RetryCount)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return app.ErrVersionConflict
	}
	return nil
}

// DueDispatch lists paid orders to hand to provider-engine now.
func (r *Repo) DueDispatch(ctx context.Context, now time.Time, limit int) ([]uuid.UUID, error) {
	rows, err := r.pool.Query(ctx, `SELECT id FROM orders
		WHERE status = 'Paid' AND held_at IS NULL AND (next_dispatch_at IS NULL OR next_dispatch_at <= $1)
		ORDER BY updated_at LIMIT $2`, now, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
}

// ListWindow pages orders created in [from, to), oldest first.
func (r *Repo) ListWindow(ctx context.Context, from, to time.Time, after *app.Cursor, limit int) ([]domain.Order, error) {
	q := `SELECT ` + orderCols + ` FROM orders WHERE created_at >= $1 AND created_at < $2`
	args := []any{from, to}
	if after != nil {
		q += ` AND (created_at, id) > ($3, $4)`
		args = append(args, after.CreatedAt, after.ID)
	}
	args = append(args, limit)
	q += fmt.Sprintf(` ORDER BY created_at, id LIMIT $%d`, len(args))
	rows, err := r.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (domain.Order, error) { return scanOrder(row) })
}

func (r *Repo) List(ctx context.Context, q app.ListQuery) ([]domain.Order, error) {
	var where []string
	var args []any
	arg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}
	if q.UserID != nil {
		where = append(where, "user_id = "+arg(*q.UserID))
	}
	if q.Status != nil {
		where = append(where, "status = "+arg(string(*q.Status)))
	}
	if q.Held {
		where = append(where, "held_at IS NOT NULL")
	}
	if q.OrderNo != "" {
		where = append(where, "order_no = "+arg(q.OrderNo))
	}
	if q.OrderNoSuffix != "" {
		where = append(where, "order_no LIKE '%' || "+arg(q.OrderNoSuffix))
	}
	if q.Stuck {
		// Waiting on a person, or on a step that should have finished.
		where = append(where, "(status = 'SupplierFailed' OR held_at IS NOT NULL OR supplier_review IS NOT NULL OR "+
			"(status IN ('Paid', 'Processing', 'RefundPending') AND updated_at < "+arg(q.StuckAfter)+"))")
	}
	if q.After != nil {
		where = append(where, "(created_at, id) < ("+arg(q.After.CreatedAt)+", "+arg(q.After.ID)+")")
	}
	sql := `SELECT ` + orderCols + ` FROM orders`
	if len(where) > 0 {
		sql += " WHERE " + strings.Join(where, " AND ")
	}
	sql += " ORDER BY created_at DESC, id DESC LIMIT " + arg(q.Limit)
	rows, err := r.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (domain.Order, error) { return scanOrder(row) })
}

func (r *Repo) History(ctx context.Context, id uuid.UUID) ([]domain.StatusChange, error) {
	rows, err := r.pool.Query(ctx, `SELECT order_id, from_status, to_status, reason, actor, actor_id, created_at
		FROM order_status_history WHERE order_id = $1 ORDER BY id`, id)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (domain.StatusChange, error) {
		var h domain.StatusChange
		var from *string
		var to, actor string
		err := row.Scan(&h.OrderID, &from, &to, &h.Reason, &actor, &h.ActorID, &h.CreatedAt)
		if from != nil {
			f := domain.Status(*from)
			h.From = &f
		}
		h.To, h.Actor = domain.Status(to), domain.Actor(actor)
		return h, err
	})
}

func (r *Repo) UnpaidBefore(ctx context.Context, t time.Time, limit int) ([]uuid.UUID, error) {
	rows, err := r.pool.Query(ctx, `SELECT id FROM orders
		WHERE status IN ('Created', 'AwaitingPayment') AND held_at IS NULL AND created_at < $1
		ORDER BY created_at LIMIT $2`, t, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
}

// Stats counts orders created since `since` by status, plus what waits on a
// person now (same definition of stuck as List).
func (r *Repo) Stats(ctx context.Context, since, stuckBefore time.Time) (app.Stats, error) {
	st := app.Stats{Since: since.UTC(), ByStatus: map[string]int{}}
	rows, err := r.pool.Query(ctx, `SELECT status, count(*) FROM orders WHERE created_at >= $1 GROUP BY status`, since)
	if err != nil {
		return st, err
	}
	for rows.Next() {
		var s string
		var n int
		if err := rows.Scan(&s, &n); err != nil {
			rows.Close()
			return st, err
		}
		st.ByStatus[s], st.Total = n, st.Total+n
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return st, err
	}
	err = r.pool.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM orders WHERE held_at IS NOT NULL),
		(SELECT count(*) FROM orders WHERE status = 'SupplierFailed' OR held_at IS NOT NULL OR supplier_review IS NOT NULL
			OR (status IN ('Paid', 'Processing', 'RefundPending') AND updated_at < $1)),
		(SELECT count(*) FROM refund_approvals WHERE status = 'pending')`, stuckBefore).Scan(&st.Held, &st.Stuck, &st.PendingApprovals)
	return st, err
}
