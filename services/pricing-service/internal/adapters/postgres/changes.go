package postgres

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/siavashbnd/jslmport/services/pricing-service/internal/app"
	"github.com/siavashbnd/jslmport/services/pricing-service/internal/domain"
	"github.com/siavashbnd/jslmport/shared/go/pgxutil"
)

const changeCols = `id, kind, payload, result, flagged, requested_by, reason, status, decided_by, decision_note,
	decided_at, applied_id, created_at`

func scanChange(row pgx.Row) (app.ChangeRequest, error) {
	var c app.ChangeRequest
	err := row.Scan(&c.ID, &c.Kind, &c.Payload, &c.Result, &c.Flagged, &c.RequestedBy, &c.Reason, &c.Status,
		&c.DecidedBy, &c.DecisionNote, &c.DecidedAt, &c.AppliedID, &c.CreatedAt)
	return c, err
}

func (r *Repo) CreateChange(ctx context.Context, c app.ChangeRequest) error {
	_, err := r.pool.Exec(ctx, `INSERT INTO change_requests (`+changeCols+`) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)`,
		c.ID, c.Kind, c.Payload, c.Result, c.Flagged, c.RequestedBy, c.Reason, c.Status, c.DecidedBy, c.DecisionNote,
		c.DecidedAt, c.AppliedID, c.CreatedAt)
	if pgxutil.IsUniqueViolation(err) {
		return app.ErrDuplicate
	}
	return err
}

func (r *Repo) Change(ctx context.Context, id uuid.UUID) (*app.ChangeRequest, error) {
	c, err := scanChange(r.pool.QueryRow(ctx, `SELECT `+changeCols+` FROM change_requests WHERE id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &c, nil
}

func (r *Repo) ListChanges(ctx context.Context, q app.ChangeQuery) ([]app.ChangeRequest, error) {
	rows, err := r.pool.Query(ctx, `SELECT `+changeCols+` FROM change_requests
		WHERE ($1 = '' OR status = $1) AND ($2 = '' OR kind = $2) AND ($3::uuid IS NULL OR id < $3)
		ORDER BY id DESC LIMIT $4`, q.Status, q.Kind, q.Cursor, q.Limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (app.ChangeRequest, error) { return scanChange(row) })
}

// DecideChange records the decision and applies an approved change in one
// transaction; if someone decided the request first nothing is applied.
func (r *Repo) DecideChange(ctx context.Context, c app.ChangeRequest, rate *domain.FxRate, rule *domain.Rule) error {
	return pgxutil.WithTx(ctx, r.pool, func(tx pgx.Tx) error {
		if rate != nil {
			if _, err := tx.Exec(ctx, `INSERT INTO fx_rates (id, base, quote, rate, source, recorded_at, valid_from, valid_until, created_by)
				VALUES ($1,$2,$3,$4::numeric,$5,$6,$7,$8,$9)`, rate.ID, rate.Base, rate.Quote, rate.Rate, rate.Source,
				rate.RecordedAt, rate.ValidFrom, rate.ValidUntil, rate.CreatedBy); err != nil {
				return err
			}
		}
		if rule != nil {
			if err := insertRule(ctx, tx, *rule); err != nil {
				return err
			}
		}
		tag, err := tx.Exec(ctx, `UPDATE change_requests SET status = $2, decided_by = $3, decision_note = $4,
			decided_at = $5, applied_id = $6 WHERE id = $1 AND status = 'pending'`,
			c.ID, c.Status, c.DecidedBy, c.DecisionNote, c.DecidedAt, c.AppliedID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return app.ErrDecided
		}
		return nil
	})
}
