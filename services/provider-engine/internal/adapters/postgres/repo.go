// Package postgres implements app.Repository on the provider-engine database.
package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/siavashbnd/jslmport/services/provider-engine/internal/app"
	"github.com/siavashbnd/jslmport/services/provider-engine/internal/domain"
	"github.com/siavashbnd/jslmport/shared/go/outbox"
	"github.com/siavashbnd/jslmport/shared/go/pgxutil"
)

type Repo struct {
	pool *pgxpool.Pool
	// FirstPollAfter: when a claimed request is first polled if the
	// dispatcher never records its answer (crash during the call).
	FirstPollAfter time.Duration
}

func New(pool *pgxpool.Pool) *Repo { return &Repo{pool: pool, FirstPollAfter: 30 * time.Second} }

var _ app.Repository = (*Repo)(nil)

const orderCols = `id, order_id, product_id, operator_code, recipient_msisdn, face_amount, face_currency, status,
	provider_code, provider_reference, error_code, error_retryable, error_message, correlation_id, request_hash,
	version, created_at, updated_at`

func scanOrder(row pgx.Row) (domain.Order, error) {
	var o domain.Order
	var status string
	var code, msg *string
	var retry *bool
	err := row.Scan(&o.ID, &o.OrderID, &o.ProductID, &o.OperatorCode, &o.RecipientMSISDN, &o.FaceValue.Amount,
		&o.FaceValue.Currency, &status, &o.ProviderCode, &o.ProviderReference, &code, &retry, &msg, &o.CorrelationID,
		&o.RequestHash, &o.Version, &o.CreatedAt, &o.UpdatedAt)
	o.Status = domain.OrderStatus(status)
	o.Error = errFrom(code, retry, msg)
	return o, err
}

func errFrom(code *string, retry *bool, msg *string) *domain.SupplierError {
	if code == nil {
		return nil
	}
	e := &domain.SupplierError{Code: domain.ErrorCode(*code)}
	if retry != nil {
		e.Retryable = *retry
	}
	if msg != nil {
		e.Message = *msg
	}
	return e
}

func errCols(e *domain.SupplierError) (code *string, retry *bool, msg *string) {
	if e == nil {
		return nil, nil, nil
	}
	c := string(e.Code)
	r := e.Retryable
	if e.Message != "" {
		m := e.Message
		msg = &m
	}
	return &c, &r, msg
}

const requestCols = `id, supplier_order_id, order_id, provider_code, provider_sku, attempt, request_ref, status, not_sent,
	provider_reference, normalized_error, retryable, error_message, delivered_amount, raw_response_redacted, latency_ms,
	requested_by, version, polls, not_found_count, next_poll_at, escalated_at, sent_at, completed_at, created_at, updated_at`

func scanRequest(row pgx.Row) (domain.Request, error) {
	var r domain.Request
	var status string
	var code, msg *string
	var retry *bool
	var raw []byte
	err := row.Scan(&r.ID, &r.SupplierOrderID, &r.OrderID, &r.ProviderCode, &r.ProviderSKU, &r.Attempt, &r.RequestRef,
		&status, &r.NotSent, &r.ProviderReference, &code, &retry, &msg, &r.DeliveredAmount, &raw, &r.LatencyMS,
		&r.RequestedBy, &r.Version, &r.Polls, &r.NotFoundCount, &r.NextPollAt, &r.EscalatedAt, &r.SentAt,
		&r.CompletedAt, &r.CreatedAt, &r.UpdatedAt)
	if err != nil {
		return r, err
	}
	r.Status = domain.RequestStatus(status)
	r.Error = errFrom(code, retry, msg)
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &r.Raw)
	}
	return r, nil
}

func rawJSON(m map[string]any) ([]byte, error) {
	if m == nil {
		return nil, nil
	}
	return json.Marshal(m)
}

func insertRequest(ctx context.Context, tx pgx.Tx, r domain.Request) error {
	code, retry, msg := errCols(r.Error)
	raw, err := rawJSON(r.Raw)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO provider_requests (`+requestCols+`)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26)`,
		r.ID, r.SupplierOrderID, r.OrderID, r.ProviderCode, r.ProviderSKU, r.Attempt, r.RequestRef, string(r.Status),
		r.NotSent, r.ProviderReference, code, retry, msg, r.DeliveredAmount, raw, r.LatencyMS, r.RequestedBy, r.Version,
		r.Polls, r.NotFoundCount, r.NextPollAt, r.EscalatedAt, r.SentAt, r.CompletedAt, r.CreatedAt, r.UpdatedAt)
	if pgxutil.IsUniqueViolation(err) {
		return app.ErrDuplicate
	}
	return err
}

func writeEvents(ctx context.Context, tx pgx.Tx, evs []app.Event) error {
	for _, e := range evs {
		if err := outbox.Insert(ctx, tx, e.RoutingKey, e.Envelope); err != nil {
			return err
		}
	}
	return nil
}

func (r *Repo) CreateOrder(ctx context.Context, o domain.Order, req domain.Request, evs []app.Event) error {
	return pgxutil.WithTx(ctx, r.pool, func(tx pgx.Tx) error {
		code, retry, msg := errCols(o.Error)
		_, err := tx.Exec(ctx, `INSERT INTO supplier_orders (`+orderCols+`)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18)`,
			o.ID, o.OrderID, o.ProductID, o.OperatorCode, o.RecipientMSISDN, o.FaceValue.Amount, o.FaceValue.Currency,
			string(o.Status), o.ProviderCode, o.ProviderReference, code, retry, msg, o.CorrelationID, o.RequestHash,
			o.Version, o.CreatedAt, o.UpdatedAt)
		if pgxutil.IsUniqueViolation(err) {
			return app.ErrDuplicate
		}
		if err != nil {
			return err
		}
		if err := insertRequest(ctx, tx, req); err != nil {
			return err
		}
		return writeEvents(ctx, tx, evs)
	})
}

func (r *Repo) oneOrder(ctx context.Context, where string, arg any) (*domain.Order, error) {
	o, err := scanOrder(r.pool.QueryRow(ctx, `SELECT `+orderCols+` FROM supplier_orders WHERE `+where, arg))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &o, nil
}

func (r *Repo) GetOrder(ctx context.Context, id uuid.UUID) (*domain.Order, error) {
	return r.oneOrder(ctx, `id = $1`, id)
}

func (r *Repo) GetOrderByOrderID(ctx context.Context, orderID uuid.UUID) (*domain.Order, error) {
	return r.oneOrder(ctx, `order_id = $1`, orderID)
}

func (r *Repo) ListOrders(ctx context.Context, from, to time.Time, after *app.Cursor, limit int) ([]domain.Order, error) {
	q := `SELECT ` + orderCols + ` FROM supplier_orders WHERE created_at >= $1 AND created_at < $2`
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

func (r *Repo) requests(ctx context.Context, q string, args ...any) ([]domain.Request, error) {
	rows, err := r.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.Request{}
	for rows.Next() {
		x, err := scanRequest(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

func (r *Repo) Requests(ctx context.Context, id uuid.UUID) ([]domain.Request, error) {
	return r.requests(ctx, `SELECT `+requestCols+` FROM provider_requests WHERE supplier_order_id = $1 ORDER BY attempt`, id)
}

func (r *Repo) GetRequestByRef(ctx context.Context, ref string) (*domain.Request, error) {
	x, err := scanRequest(r.pool.QueryRow(ctx, `SELECT `+requestCols+` FROM provider_requests WHERE request_ref = $1`, ref))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &x, nil
}

func updateOrder(ctx context.Context, tx pgx.Tx, o domain.Order, prev int) error {
	code, retry, msg := errCols(o.Error)
	tag, err := tx.Exec(ctx, `UPDATE supplier_orders SET status = $3, provider_code = $4, provider_reference = $5,
		error_code = $6, error_retryable = $7, error_message = $8, version = $9, updated_at = $10
		WHERE id = $1 AND version = $2`,
		o.ID, prev, string(o.Status), o.ProviderCode, o.ProviderReference, code, retry, msg, o.Version, o.UpdatedAt)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return app.ErrVersionConflict
	}
	return nil
}

func (r *Repo) AddRequest(ctx context.Context, o domain.Order, prev int, req domain.Request, evs []app.Event) error {
	return pgxutil.WithTx(ctx, r.pool, func(tx pgx.Tx) error {
		if err := updateOrder(ctx, tx, o, prev); err != nil {
			return err
		}
		if err := insertRequest(ctx, tx, req); err != nil {
			return err
		}
		return writeEvents(ctx, tx, evs)
	})
}

func (r *Repo) ClaimPending(ctx context.Context, now time.Time, limit int) ([]domain.Request, error) {
	return r.requests(ctx, `UPDATE provider_requests SET status = 'sent', sent_at = $1, updated_at = $1,
		next_poll_at = $2, version = version + 1
		WHERE id IN (SELECT id FROM provider_requests WHERE status = 'pending'
			ORDER BY created_at LIMIT $3 FOR UPDATE SKIP LOCKED)
		RETURNING `+requestCols, now, now.Add(r.FirstPollAfter), limit)
}

func (r *Repo) DuePolls(ctx context.Context, now time.Time, limit int) ([]domain.Request, error) {
	return r.requests(ctx, `SELECT `+requestCols+` FROM provider_requests
		WHERE status IN ('sent', 'processing', 'unknown') AND next_poll_at <= $1
		ORDER BY next_poll_at LIMIT $2`, now, limit)
}

func (r *Repo) SaveRequest(ctx context.Context, req domain.Request, prev int, o *domain.Order, prevOrder int, evs []app.Event) error {
	return pgxutil.WithTx(ctx, r.pool, func(tx pgx.Tx) error {
		code, retry, msg := errCols(req.Error)
		raw, err := rawJSON(req.Raw)
		if err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE provider_requests SET status = $3, not_sent = $4, provider_reference = $5,
			normalized_error = $6, retryable = $7, error_message = $8, delivered_amount = $9, raw_response_redacted = $10,
			latency_ms = $11, version = $12, polls = $13, not_found_count = $14, next_poll_at = $15, escalated_at = $16,
			sent_at = $17, completed_at = $18, updated_at = $19
			WHERE id = $1 AND version = $2`,
			req.ID, prev, string(req.Status), req.NotSent, req.ProviderReference, code, retry, msg, req.DeliveredAmount,
			raw, req.LatencyMS, req.Version, req.Polls, req.NotFoundCount, req.NextPollAt, req.EscalatedAt, req.SentAt,
			req.CompletedAt, req.UpdatedAt)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return app.ErrVersionConflict
		}
		if o != nil {
			if err := updateOrder(ctx, tx, *o, prevOrder); err != nil {
				return err
			}
		}
		return writeEvents(ctx, tx, evs)
	})
}

func (r *Repo) AddCallback(ctx context.Context, c app.CallbackRecord) error {
	payload, err := json.Marshal(c.Payload)
	if err != nil {
		return err
	}
	var ref *string
	if c.Ref != "" {
		ref = &c.Ref
	}
	_, err = r.pool.Exec(ctx, `INSERT INTO provider_callbacks (provider_code, request_ref, payload, signature_valid, remote_ip, received_at)
		VALUES ($1, $2, $3, $4, $5, $6)`, c.ProviderCode, ref, payload, c.SignatureValid, c.RemoteIP, c.ReceivedAt)
	return err
}

func (r *Repo) SetHealth(ctx context.Context, h app.HealthRecord) error {
	_, err := r.pool.Exec(ctx, `INSERT INTO provider_health (provider_code, healthy, last_error, checked_at)
		VALUES ($1, $2, $3, $4) ON CONFLICT (provider_code) DO UPDATE
		SET healthy = EXCLUDED.healthy, last_error = EXCLUDED.last_error, checked_at = EXCLUDED.checked_at`,
		h.ProviderCode, h.Healthy, h.LastError, h.CheckedAt)
	return err
}

func (r *Repo) Health(ctx context.Context) ([]app.HealthRecord, error) {
	rows, err := r.pool.Query(ctx, `SELECT provider_code, healthy, last_error, checked_at FROM provider_health ORDER BY provider_code`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []app.HealthRecord{}
	for rows.Next() {
		var h app.HealthRecord
		if err := rows.Scan(&h.ProviderCode, &h.Healthy, &h.LastError, &h.CheckedAt); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

func (r *Repo) SuccessRatio(ctx context.Context, provider string, since time.Time) (*float64, error) {
	var ok, total int
	err := r.pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE status = 'succeeded'),
		count(*) FILTER (WHERE status IN ('succeeded', 'failed') AND NOT not_sent)
		FROM provider_requests WHERE provider_code = $1 AND completed_at >= $2`, provider, since).Scan(&ok, &total)
	if err != nil || total == 0 {
		return nil, err
	}
	v := float64(ok) / float64(total)
	return &v, nil
}

func (r *Repo) RequestsCreatedBetween(ctx context.Context, from, to time.Time) ([]domain.Request, error) {
	return r.requests(ctx, `SELECT `+requestCols+` FROM provider_requests
		WHERE created_at >= $1 AND created_at < $2 ORDER BY created_at`, from, to)
}

func (r *Repo) StartRun(ctx context.Context, run app.RecoRun) (int64, error) {
	var id int64
	err := r.pool.QueryRow(ctx, `INSERT INTO reconciliation_runs (window_from, window_to, trigger, started_by, started_at)
		VALUES ($1, $2, $3, $4, $5) RETURNING id`, run.WindowFrom, run.WindowTo, run.Trigger, run.StartedBy, run.StartedAt).Scan(&id)
	if pgxutil.IsUniqueViolation(err) {
		return 0, app.ErrDuplicate
	}
	return id, err
}

func (r *Repo) AddMismatch(ctx context.Context, m app.Mismatch) error {
	if m.Details == nil {
		m.Details = map[string]any{}
	}
	d, err := json.Marshal(m.Details)
	if err != nil {
		return err
	}
	_, err = r.pool.Exec(ctx, `INSERT INTO reconciliation_mismatches (run_id, request_id, request_ref, provider_code, kind, ours, theirs, details, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`, m.RunID, m.RequestID, m.RequestRef, m.ProviderCode, m.Kind, m.Ours, m.Theirs, d, m.CreatedAt)
	return err
}

func (r *Repo) FinishRun(ctx context.Context, id int64, checked, mismatches, errs int, at time.Time) error {
	_, err := r.pool.Exec(ctx, `UPDATE reconciliation_runs SET checked = $2, mismatches = $3, errors = $4, finished_at = $5 WHERE id = $1`,
		id, checked, mismatches, errs, at)
	return err
}

const runCols = `id, window_from, window_to, trigger, started_by, started_at, finished_at, checked, mismatches, errors`

func (r *Repo) Runs(ctx context.Context, limit int) ([]app.RecoRun, error) {
	rows, err := r.pool.Query(ctx, `SELECT `+runCols+` FROM reconciliation_runs ORDER BY id DESC LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []app.RecoRun{}
	for rows.Next() {
		var x app.RecoRun
		if err := rows.Scan(&x.ID, &x.WindowFrom, &x.WindowTo, &x.Trigger, &x.StartedBy, &x.StartedAt, &x.FinishedAt,
			&x.Checked, &x.Mismatches, &x.Errors); err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

func (r *Repo) Mismatches(ctx context.Context, runID int64) ([]app.Mismatch, error) {
	rows, err := r.pool.Query(ctx, `SELECT run_id, request_id, request_ref, provider_code, kind, ours, theirs, details, created_at
		FROM reconciliation_mismatches WHERE run_id = $1 ORDER BY id`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []app.Mismatch{}
	for rows.Next() {
		var m app.Mismatch
		var d []byte
		if err := rows.Scan(&m.RunID, &m.RequestID, &m.RequestRef, &m.ProviderCode, &m.Kind, &m.Ours, &m.Theirs, &d, &m.CreatedAt); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(d, &m.Details)
		out = append(out, m)
	}
	return out, rows.Err()
}
