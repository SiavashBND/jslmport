// Package postgres implements app.Repository on the payment database.
package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/siavashbnd/jslmport/services/payment-service/internal/app"
	"github.com/siavashbnd/jslmport/services/payment-service/internal/domain"
	"github.com/siavashbnd/jslmport/shared/go/outbox"
	"github.com/siavashbnd/jslmport/shared/go/pgxutil"
)

type Repo struct{ pool *pgxpool.Pool }

func New(pool *pgxpool.Pool) *Repo { return &Repo{pool: pool} }

var _ app.Repository = (*Repo)(nil)

const intentCols = `id, order_id, user_id, amount, currency, refunded_amount, gateway, status, authority,
	redirect_url, return_url, gateway_reference, failure_reason, gateway_message, correlation_id, version,
	expires_at, created_at, updated_at, verified_at, review_reason, paid_amount`

func scanIntent(row pgx.Row) (domain.Intent, error) {
	var in domain.Intent
	var status string
	var reason, review *string
	err := row.Scan(&in.ID, &in.OrderID, &in.UserID, &in.Amount.Amount, &in.Amount.Currency, &in.RefundedAmount,
		&in.Gateway, &status, &in.Authority, &in.RedirectURL, &in.ReturnURL, &in.GatewayReference, &reason,
		&in.GatewayMessage, &in.CorrelationID, &in.Version, &in.ExpiresAt, &in.CreatedAt, &in.UpdatedAt, &in.VerifiedAt,
		&review, &in.PaidAmount)
	in.Status = domain.Status(status)
	if review != nil {
		rr := domain.ReviewReason(*review)
		in.ReviewReason = &rr
	}
	if reason != nil {
		fr := domain.FailureReason(*reason)
		in.FailureReason = &fr
	}
	return in, err
}

func reasonText(r *domain.FailureReason) *string {
	if r == nil {
		return nil
	}
	s := string(*r)
	return &s
}

func reviewText(r *domain.ReviewReason) *string {
	if r == nil {
		return nil
	}
	s := string(*r)
	return &s
}

func (r *Repo) CreateIntent(ctx context.Context, in domain.Intent) error {
	_, err := r.pool.Exec(ctx, `INSERT INTO payment_intents (`+intentCols+`)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22)`,
		in.ID, in.OrderID, in.UserID, in.Amount.Amount, in.Amount.Currency, in.RefundedAmount, in.Gateway,
		string(in.Status), in.Authority, in.RedirectURL, in.ReturnURL, in.GatewayReference, reasonText(in.FailureReason),
		in.GatewayMessage, in.CorrelationID, in.Version, in.ExpiresAt, in.CreatedAt, in.UpdatedAt, in.VerifiedAt,
		reviewText(in.ReviewReason), in.PaidAmount)
	if pgxutil.IsUniqueViolation(err) {
		return app.ErrDuplicate
	}
	return err
}

func (r *Repo) getOne(ctx context.Context, where string, args ...any) (*domain.Intent, error) {
	in, err := scanIntent(r.pool.QueryRow(ctx, `SELECT `+intentCols+` FROM payment_intents WHERE `+where, args...))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &in, nil
}

func (r *Repo) GetIntent(ctx context.Context, id uuid.UUID) (*domain.Intent, error) {
	return r.getOne(ctx, `id = $1`, id)
}

func (r *Repo) GetIntentByOrder(ctx context.Context, orderID uuid.UUID) (*domain.Intent, error) {
	return r.getOne(ctx, `order_id = $1`, orderID)
}

func (r *Repo) GetIntentByAuthority(ctx context.Context, gateway, authority string) (*domain.Intent, error) {
	return r.getOne(ctx, `gateway = $1 AND authority = $2`, gateway, authority)
}

func saveIntent(ctx context.Context, tx pgx.Tx, in domain.Intent, prevVersion int) error {
	tag, err := tx.Exec(ctx, `UPDATE payment_intents SET status = $3, authority = $4, redirect_url = $5,
		gateway_reference = $6, failure_reason = $7, gateway_message = $8, refunded_amount = $9,
		version = $10, updated_at = $11, verified_at = $12, review_reason = $13, paid_amount = $14
		WHERE id = $1 AND version = $2`,
		in.ID, prevVersion, string(in.Status), in.Authority, in.RedirectURL, in.GatewayReference,
		reasonText(in.FailureReason), in.GatewayMessage, in.RefundedAmount, in.Version, in.UpdatedAt, in.VerifiedAt,
		reviewText(in.ReviewReason), in.PaidAmount)
	if pgxutil.IsUniqueViolation(err) {
		// The bank reference already settled another payment: never accept it twice.
		return app.ErrReferenceReused
	}
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return app.ErrVersionConflict
	}
	return nil
}

func writeEvents(ctx context.Context, tx pgx.Tx, evs []app.Event) error {
	for _, e := range evs {
		if err := outbox.Insert(ctx, tx, e.RoutingKey, e.Envelope); err != nil {
			return err
		}
	}
	return nil
}

func (r *Repo) SaveIntent(ctx context.Context, in domain.Intent, prevVersion int, evs []app.Event) error {
	return pgxutil.WithTx(ctx, r.pool, func(tx pgx.Tx) error {
		if err := saveIntent(ctx, tx, in, prevVersion); err != nil {
			return err
		}
		return writeEvents(ctx, tx, evs)
	})
}

func (r *Repo) OpenIntents(ctx context.Context, before, now time.Time, limit int) ([]domain.Intent, error) {
	rows, err := r.pool.Query(ctx, `SELECT `+intentCols+` FROM payment_intents
		WHERE status IN ('created', 'redirected') AND (updated_at < $1 OR expires_at <= $2)
		ORDER BY updated_at LIMIT $3`, before, now, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Intent
	for rows.Next() {
		in, err := scanIntent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, in)
	}
	return out, rows.Err()
}

func (r *Repo) AddAttempt(ctx context.Context, a app.Attempt) error {
	var msg *string
	if a.Message != "" {
		msg = &a.Message
	}
	_, err := r.pool.Exec(ctx, `INSERT INTO payment_attempts (intent_id, operation, outcome, message, latency_ms, created_at)
		VALUES ($1, $2, $3, $4, $5, $6)`, a.IntentID, a.Operation, a.Outcome, msg, a.Latency.Milliseconds(), a.CreatedAt)
	return err
}

func (r *Repo) AddCallback(ctx context.Context, c app.CallbackRecord) error {
	payload, err := json.Marshal(c.Payload)
	if err != nil {
		return err
	}
	var authority *string
	if c.Authority != "" {
		authority = &c.Authority
	}
	_, err = r.pool.Exec(ctx, `INSERT INTO gateway_callbacks (gateway, authority, intent_id, payload, signature_valid, remote_ip, received_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`, c.Gateway, authority, c.IntentID, payload, c.SignatureValid, c.RemoteIP, c.ReceivedAt)
	return err
}

const refundCols = `id, payment_id, refund_ref, amount, currency, reason, status, gateway_reference, failure_reason, created_at, completed_at`

func scanRefund(row pgx.Row) (domain.Refund, error) {
	var f domain.Refund
	var status string
	err := row.Scan(&f.ID, &f.PaymentID, &f.RefundRef, &f.Amount.Amount, &f.Amount.Currency, &f.Reason, &status,
		&f.GatewayReference, &f.FailureReason, &f.CreatedAt, &f.CompletedAt)
	f.Status = domain.RefundStatus(status)
	return f, err
}

func (r *Repo) CreateRefund(ctx context.Context, f domain.Refund) (domain.Refund, bool, error) {
	tag, err := r.pool.Exec(ctx, `INSERT INTO refunds (`+refundCols+`)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11) ON CONFLICT (refund_ref) DO NOTHING`,
		f.ID, f.PaymentID, f.RefundRef, f.Amount.Amount, f.Amount.Currency, f.Reason, string(f.Status),
		f.GatewayReference, f.FailureReason, f.CreatedAt, f.CompletedAt)
	if err != nil {
		return domain.Refund{}, false, err
	}
	if tag.RowsAffected() == 1 {
		return f, true, nil
	}
	got, err := scanRefund(r.pool.QueryRow(ctx, `SELECT `+refundCols+` FROM refunds WHERE refund_ref = $1`, f.RefundRef))
	return got, false, err
}

func (r *Repo) Refunds(ctx context.Context, paymentID uuid.UUID) ([]domain.Refund, error) {
	rows, err := r.pool.Query(ctx, `SELECT `+refundCols+` FROM refunds WHERE payment_id = $1 ORDER BY created_at, id`, paymentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.Refund{}
	for rows.Next() {
		f, err := scanRefund(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

func (r *Repo) CompleteRefund(ctx context.Context, f domain.Refund, in domain.Intent, prevVersion int, evs []app.Event) error {
	return pgxutil.WithTx(ctx, r.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE refunds SET status = 'completed', gateway_reference = $2, completed_at = $3
			WHERE id = $1 AND status = 'pending'`, f.ID, f.GatewayReference, f.CompletedAt)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			// Completed by a concurrent retry: nothing more to apply.
			return nil
		}
		if err := saveIntent(ctx, tx, in, prevVersion); err != nil {
			return err
		}
		return writeEvents(ctx, tx, evs)
	})
}

func (r *Repo) FailRefund(ctx context.Context, f domain.Refund) error {
	_, err := r.pool.Exec(ctx, `UPDATE refunds SET status = 'failed', failure_reason = $2 WHERE id = $1 AND status = 'pending'`,
		f.ID, f.FailureReason)
	return err
}
