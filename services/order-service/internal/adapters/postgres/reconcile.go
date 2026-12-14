package postgres

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"github.com/siavashbnd/jslmport/services/order-service/internal/app"
	"github.com/siavashbnd/jslmport/shared/go/pgxutil"
)

const runCols = `id, window_from, window_to, trigger, started_by, status, checked, mismatches, error, started_at, finished_at`

func scanRun(row pgx.Row) (app.RecoRun, error) {
	var x app.RecoRun
	err := row.Scan(&x.ID, &x.WindowFrom, &x.WindowTo, &x.Trigger, &x.StartedBy, &x.Status, &x.Checked, &x.Mismatches,
		&x.Error, &x.StartedAt, &x.FinishedAt)
	return x, err
}

func (r *Repo) StartRun(ctx context.Context, x app.RecoRun) (app.RecoRun, error) {
	err := r.pool.QueryRow(ctx, `INSERT INTO reconciliation_runs (window_from, window_to, trigger, started_by, status, started_at)
		VALUES ($1, $2, $3, $4, $5, $6) RETURNING id`, x.WindowFrom, x.WindowTo, x.Trigger, x.StartedBy, x.Status, x.StartedAt).Scan(&x.ID)
	if pgxutil.IsUniqueViolation(err) {
		return x, app.ErrRunExists
	}
	return x, err
}

func nonNil(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	return m
}

func (r *Repo) AddMismatch(ctx context.Context, m app.Mismatch) error {
	_, err := r.pool.Exec(ctx, `INSERT INTO reconciliation_mismatches (run_id, order_id, payment_id, supplier_order_id, kind,
		severity, order_state, payment_state, supplier_state, created_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
		m.RunID, m.OrderID, m.PaymentID, m.SupplierOrderID, m.Kind, m.Severity, nonNil(m.Order), nonNil(m.Payment),
		nonNil(m.Supplier), m.CreatedAt)
	return err
}

func (r *Repo) FinishRun(ctx context.Context, x app.RecoRun) error {
	_, err := r.pool.Exec(ctx, `UPDATE reconciliation_runs SET status = $2, checked = $3, mismatches = $4, error = $5, finished_at = $6
		WHERE id = $1`, x.ID, x.Status, x.Checked, x.Mismatches, x.Error, x.FinishedAt)
	return err
}

func (r *Repo) Runs(ctx context.Context, limit int) ([]app.RecoRun, error) {
	rows, err := r.pool.Query(ctx, `SELECT `+runCols+` FROM reconciliation_runs ORDER BY id DESC LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (app.RecoRun, error) { return scanRun(row) })
}

func (r *Repo) LastCompletedRun(ctx context.Context) (*app.RecoRun, error) {
	x, err := scanRun(r.pool.QueryRow(ctx, `SELECT `+runCols+` FROM reconciliation_runs WHERE status = 'completed'
		ORDER BY finished_at DESC LIMIT 1`))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &x, nil
}

func (r *Repo) Mismatches(ctx context.Context, runID int64) ([]app.Mismatch, error) {
	rows, err := r.pool.Query(ctx, `SELECT run_id, order_id, payment_id, supplier_order_id, kind, severity, order_state,
		payment_state, supplier_state, created_at FROM reconciliation_mismatches WHERE run_id = $1 ORDER BY id`, runID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (app.Mismatch, error) {
		var m app.Mismatch
		err := row.Scan(&m.RunID, &m.OrderID, &m.PaymentID, &m.SupplierOrderID, &m.Kind, &m.Severity, &m.Order,
			&m.Payment, &m.Supplier, &m.CreatedAt)
		return m, err
	})
}
