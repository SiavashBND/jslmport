// Package postgres stores notifications (pgx).
package postgres

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/siavashbnd/jslmport/services/notification-service/internal/app"
	"github.com/siavashbnd/jslmport/services/notification-service/internal/domain"
	"github.com/siavashbnd/jslmport/shared/go/money"
	"github.com/siavashbnd/jslmport/shared/go/pgxutil"
)

type Repo struct{ pool *pgxpool.Pool }

func New(pool *pgxpool.Pool) *Repo { return &Repo{pool: pool} }

var _ app.Repository = (*Repo)(nil)

const columns = `id, event_id, event_type, order_id, user_id, channel, template, amount, currency, correlation_id,
	status, skip_reason, language, parts, provider_ref, attempts, last_error, send_after, next_attempt_at,
	created_at, sent_at, updated_at`

func (r *Repo) Enqueue(ctx context.Context, n domain.Notification) (bool, error) {
	var amount *int64
	var currency *string
	if n.Amount != nil {
		amount, currency = &n.Amount.Amount, &n.Amount.Currency
	}
	tag, err := pgxutil.DB(ctx, r.pool).Exec(ctx, `
		INSERT INTO notifications (id, event_id, event_type, order_id, user_id, channel, template, amount, currency,
			correlation_id, status, send_after, next_attempt_at, created_at, updated_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15)
		ON CONFLICT DO NOTHING`,
		n.ID, n.EventID, n.EventType, n.OrderID, n.UserID, n.Channel, string(n.Template), amount, currency,
		n.CorrelationID, string(n.Status), n.SendAfter, n.NextAttemptAt, n.CreatedAt, n.UpdatedAt)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

func (r *Repo) WithDue(ctx context.Context, now time.Time, fn func(n *domain.Notification) error) (bool, error) {
	found := false
	err := pgxutil.WithTx(ctx, r.pool, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `SELECT `+columns+` FROM notifications
			WHERE status = 'pending' AND next_attempt_at <= $1
			ORDER BY next_attempt_at, id
			LIMIT 1 FOR UPDATE SKIP LOCKED`, now)
		n, err := scan(row)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		found = true
		if err := fn(&n); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE notifications SET status=$2, skip_reason=$3, language=$4, parts=$5, provider_ref=$6,
			attempts=$7, last_error=$8, next_attempt_at=$9, sent_at=$10, updated_at=$11 WHERE id=$1`,
			n.ID, string(n.Status), n.SkipReason, n.Language, n.Parts, n.ProviderRef, n.Attempts, n.LastError,
			n.NextAttemptAt, n.SentAt, n.UpdatedAt)
		return err
	})
	return found, err
}

func (r *Repo) List(ctx context.Context, f app.ListFilter) ([]domain.Notification, string, error) {
	q := `SELECT ` + columns + ` FROM notifications WHERE ($1::uuid IS NULL OR user_id = $1)
		AND ($2::uuid IS NULL OR order_id = $2) AND ($3::uuid IS NULL OR id < $3)
		ORDER BY id DESC LIMIT $4`
	var cursor *uuid.UUID
	if f.Cursor != "" {
		c, err := uuid.Parse(f.Cursor)
		if err != nil {
			return nil, "", err
		}
		cursor = &c
	}
	rows, err := r.pool.Query(ctx, q, f.UserID, f.OrderID, cursor, f.Limit+1)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	var out []domain.Notification
	for rows.Next() {
		n, err := scan(rows)
		if err != nil {
			return nil, "", err
		}
		out = append(out, n)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	next := ""
	if len(out) > f.Limit {
		out = out[:f.Limit]
		next = out[len(out)-1].ID.String()
	}
	return out, next, nil
}

func (r *Repo) Backlog(ctx context.Context, now time.Time) (int, time.Duration, error) {
	var n int
	var oldest *time.Time
	err := r.pool.QueryRow(ctx, `SELECT count(*), min(next_attempt_at) FILTER (WHERE next_attempt_at <= $1)
		FROM notifications WHERE status = 'pending'`, now).Scan(&n, &oldest)
	if err != nil || oldest == nil {
		return n, 0, err
	}
	return n, now.Sub(*oldest), nil
}

func scan(row pgx.Row) (domain.Notification, error) {
	var n domain.Notification
	var tpl, status string
	var amount *int64
	var currency *string
	err := row.Scan(&n.ID, &n.EventID, &n.EventType, &n.OrderID, &n.UserID, &n.Channel, &tpl, &amount, &currency,
		&n.CorrelationID, &status, &n.SkipReason, &n.Language, &n.Parts, &n.ProviderRef, &n.Attempts, &n.LastError,
		&n.SendAfter, &n.NextAttemptAt, &n.CreatedAt, &n.SentAt, &n.UpdatedAt)
	if err != nil {
		return n, err
	}
	n.Template, n.Status = domain.Template(tpl), domain.Status(status)
	if amount != nil && currency != nil {
		n.Amount = &money.Money{Amount: *amount, Currency: *currency}
	}
	return n, nil
}
