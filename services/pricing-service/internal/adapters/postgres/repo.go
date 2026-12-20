// Package postgres implements app.Repository on the pricing database.
package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/siavashbnd/jslmport/services/pricing-service/internal/app"
	"github.com/siavashbnd/jslmport/services/pricing-service/internal/domain"
	"github.com/siavashbnd/jslmport/shared/go/money"
	"github.com/siavashbnd/jslmport/shared/go/pgxutil"
)

type Repo struct{ pool *pgxpool.Pool }

func New(pool *pgxpool.Pool) *Repo { return &Repo{pool: pool} }

var _ app.Repository = (*Repo)(nil)

// numeric(20,8) is read as text so no float is ever involved.
const rateCols = `id, base, quote, rate::text, source, recorded_at, valid_from, valid_until, created_by`

func scanRate(row pgx.Row) (domain.FxRate, error) {
	var r domain.FxRate
	err := row.Scan(&r.ID, &r.Base, &r.Quote, &r.Rate, &r.Source, &r.RecordedAt, &r.ValidFrom, &r.ValidUntil, &r.CreatedBy)
	return r, err
}

// CurrentRate is the most recently recorded rate valid at `at`.
func (r *Repo) CurrentRate(ctx context.Context, base, quote string, at time.Time) (*domain.FxRate, error) {
	rate, err := scanRate(r.pool.QueryRow(ctx, `SELECT `+rateCols+` FROM fx_rates
		WHERE base = $1 AND quote = $2 AND valid_from <= $3 AND valid_until > $3
		ORDER BY recorded_at DESC LIMIT 1`, base, quote, at))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &rate, nil
}

func (r *Repo) CurrentRates(ctx context.Context, at time.Time) ([]domain.FxRate, error) {
	rows, err := r.pool.Query(ctx, `SELECT DISTINCT ON (base, quote) `+rateCols+` FROM fx_rates
		WHERE valid_from <= $1 AND valid_until > $1
		ORDER BY base, quote, recorded_at DESC`, at)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (domain.FxRate, error) { return scanRate(row) })
}

func (r *Repo) CreateRate(ctx context.Context, x domain.FxRate) error {
	_, err := r.pool.Exec(ctx, `INSERT INTO fx_rates (id, base, quote, rate, source, recorded_at, valid_from, valid_until, created_by)
		VALUES ($1,$2,$3,$4::numeric,$5,$6,$7,$8,$9)`,
		x.ID, x.Base, x.Quote, x.Rate, x.Source, x.RecordedAt, x.ValidFrom, x.ValidUntil, x.CreatedBy)
	return err
}

const ruleCols = `id, scope, scope_ref, margin_bps, discount_bps, fixed_fee, fee_currency, priority, active,
	valid_from, valid_until, created_by, created_at`

func (r *Repo) Rules(ctx context.Context) ([]domain.Rule, error) {
	rows, err := r.pool.Query(ctx, `SELECT `+ruleCols+` FROM pricing_rules ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (domain.Rule, error) {
		var x domain.Rule
		var fee *int64
		var cur *string
		err := row.Scan(&x.ID, &x.Scope, &x.ScopeRef, &x.MarginBPS, &x.DiscountBPS, &fee, &cur, &x.Priority, &x.Active,
			&x.ValidFrom, &x.ValidUntil, &x.CreatedBy, &x.CreatedAt)
		if fee != nil && cur != nil {
			x.FixedFee = &money.Money{Amount: *fee, Currency: *cur}
		}
		return x, err
	})
}

func (r *Repo) CreateRule(ctx context.Context, x domain.Rule) error {
	return insertRule(ctx, r.pool, x)
}

type execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

func insertRule(ctx context.Context, db execer, x domain.Rule) error {
	var fee *int64
	var cur *string
	if x.FixedFee != nil {
		fee, cur = &x.FixedFee.Amount, &x.FixedFee.Currency
	}
	_, err := db.Exec(ctx, `INSERT INTO pricing_rules (`+ruleCols+`)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)`,
		x.ID, x.Scope, x.ScopeRef, x.MarginBPS, x.DiscountBPS, fee, cur, x.Priority, x.Active,
		x.ValidFrom, x.ValidUntil, x.CreatedBy, x.CreatedAt)
	return err
}

const quoteInsertCols = `id, user_id, product_id, product, face_value, face_currency, pay_amount, pay_currency,
	fx_rate_id, fx_rate, rule_id, breakdown, expires_at, consumed_at, consumed_by_order_id, created_at`

// quoteCols reads fx_rate as text (no float on the way out).
const quoteCols = `id, user_id, product_id, product, face_value, face_currency, pay_amount, pay_currency,
	fx_rate_id, fx_rate::text, rule_id, breakdown, expires_at, consumed_at, consumed_by_order_id, created_at`

func scanQuote(row pgx.Row) (domain.Quote, error) {
	var q domain.Quote
	var product, breakdown []byte
	err := row.Scan(&q.ID, &q.UserID, &q.ProductID, &product, &q.FaceValue.Amount, &q.FaceValue.Currency,
		&q.PayAmount.Amount, &q.PayAmount.Currency, &q.FxRateID, &q.FxRate, &q.RuleID, &breakdown,
		&q.ExpiresAt, &q.ConsumedAt, &q.ConsumedByOrderID, &q.CreatedAt)
	if err != nil {
		return q, err
	}
	if err := json.Unmarshal(product, &q.Product); err != nil {
		return q, err
	}
	return q, json.Unmarshal(breakdown, &q.Breakdown)
}

func (r *Repo) CreateQuote(ctx context.Context, q domain.Quote) error {
	product, err := json.Marshal(q.Product)
	if err != nil {
		return err
	}
	breakdown, err := json.Marshal(q.Breakdown)
	if err != nil {
		return err
	}
	_, err = r.pool.Exec(ctx, `INSERT INTO quotes (`+quoteInsertCols+`)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10::numeric,$11,$12,$13,$14,$15,$16)`,
		q.ID, q.UserID, q.ProductID, product, q.FaceValue.Amount, q.FaceValue.Currency, q.PayAmount.Amount,
		q.PayAmount.Currency, q.FxRateID, q.FxRate, q.RuleID, breakdown, q.ExpiresAt, q.ConsumedAt,
		q.ConsumedByOrderID, q.CreatedAt)
	return err
}

func quoteByID(ctx context.Context, db pgxutil.DBTX, id uuid.UUID, lock bool) (*domain.Quote, error) {
	sql := `SELECT ` + quoteCols + ` FROM quotes WHERE id = $1`
	if lock {
		sql += ` FOR UPDATE`
	}
	q, err := scanQuote(db.QueryRow(ctx, sql, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &q, nil
}

func (r *Repo) Quote(ctx context.Context, id uuid.UUID) (*domain.Quote, error) {
	return quoteByID(ctx, r.pool, id, false)
}

func (r *Repo) UpdateQuote(ctx context.Context, id uuid.UUID, fn func(*domain.Quote) error) (*domain.Quote, error) {
	var out *domain.Quote
	err := pgxutil.WithTx(ctx, r.pool, func(tx pgx.Tx) error {
		q, err := quoteByID(ctx, tx, id, true)
		if err != nil || q == nil {
			return err
		}
		if err := fn(q); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE quotes SET consumed_at = $2, consumed_by_order_id = $3 WHERE id = $1`,
			id, q.ConsumedAt, q.ConsumedByOrderID); err != nil {
			return err
		}
		out = q
		return nil
	})
	return out, err
}
