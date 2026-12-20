package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/siavashbnd/jslmport/services/order-service/internal/app"
	"github.com/siavashbnd/jslmport/shared/go/pgxutil"
)

type querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// riskStats counts every order in the window, whatever its status: a
// cancelled or unpaid order still counts, so cancelling and re-ordering
// cannot be used to get around a cap.
func riskStats(ctx context.Context, q querier, rq app.RiskQuery) (app.RiskStats, error) {
	var st app.RiskStats
	err := q.QueryRow(ctx, `SELECT
		count(*) FILTER (WHERE user_id = $1),
		coalesce(sum(pay_amount) FILTER (WHERE user_id = $1 AND pay_currency = 'IRR'), 0),
		count(*) FILTER (WHERE user_id = $1 AND created_at >= $4),
		count(*) FILTER (WHERE recipient_msisdn = $2),
		count(DISTINCT user_id) FILTER (WHERE recipient_msisdn = $2 AND user_id <> $1)
		FROM orders WHERE created_at >= $3 AND (user_id = $1 OR recipient_msisdn = $2)`,
		rq.UserID, rq.MSISDN, rq.Since, rq.BurstSince).
		Scan(&st.UserOrders, &st.UserAmount, &st.UserBurst, &st.RecipientOrders, &st.RecipientUsers)
	return st, err
}

func (r *Repo) RiskStats(ctx context.Context, q app.RiskQuery) (app.RiskStats, error) {
	return riskStats(ctx, r.pool, q)
}

func (r *Repo) RecordRisk(ctx context.Context, e app.RiskEvent) error {
	details, err := json.Marshal(e.Details)
	if err != nil {
		return err
	}
	var msisdn *string
	if e.RecipientMSISDN != "" {
		msisdn = &e.RecipientMSISDN
	}
	_, err = pgxutil.DB(ctx, r.pool).Exec(ctx, `INSERT INTO risk_events (rule, user_id, recipient_msisdn, order_id, details, created_at)
		VALUES ($1,$2,$3,$4,$5,$6)`, e.Rule, e.UserID, msisdn, e.OrderID, details, e.CreatedAt)
	return err
}

func (r *Repo) ListRiskEvents(ctx context.Context, since time.Time, limit int) ([]app.RiskEvent, error) {
	rows, err := r.pool.Query(ctx, `SELECT rule, user_id, coalesce(recipient_msisdn, ''), order_id, details, created_at
		FROM risk_events WHERE created_at >= $1 ORDER BY id DESC LIMIT $2`, since, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (app.RiskEvent, error) {
		var e app.RiskEvent
		var raw []byte
		err := row.Scan(&e.Rule, &e.UserID, &e.RecipientMSISDN, &e.OrderID, &raw, &e.CreatedAt)
		if err == nil {
			_ = json.Unmarshal(raw, &e.Details)
		}
		return e, err
	})
}

const blockCols = `id, kind, value, action, reason, actor_id, expires_at, created_at`

func scanBlock(row pgx.Row) (app.BlockEntry, error) {
	var b app.BlockEntry
	err := row.Scan(&b.ID, &b.Kind, &b.Value, &b.Action, &b.Reason, &b.ActorID, &b.ExpiresAt, &b.CreatedAt)
	return b, err
}

func (r *Repo) ActiveBlock(ctx context.Context, kind, value string, now time.Time) (*app.BlockEntry, error) {
	b, err := scanBlock(r.pool.QueryRow(ctx, `SELECT `+blockCols+` FROM blocklist
		WHERE kind = $1 AND value = $2 ORDER BY id DESC LIMIT 1`, kind, value))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if b.Action != "block" || (b.ExpiresAt != nil && !b.ExpiresAt.After(now)) {
		return nil, nil
	}
	return &b, nil
}

func (r *Repo) AddBlock(ctx context.Context, e app.BlockEntry, audit *app.AuditEntry) (int64, error) {
	var id int64
	err := pgxutil.WithTx(ctx, r.pool, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `INSERT INTO blocklist (kind, value, action, reason, actor_id, expires_at, created_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7) RETURNING id`, e.Kind, e.Value, e.Action, e.Reason, e.ActorID, e.ExpiresAt, e.CreatedAt).Scan(&id); err != nil {
			return err
		}
		return appendAudit(ctx, tx, audit)
	})
	return id, err
}

func (r *Repo) ListBlocks(ctx context.Context, kind, value string, limit int) ([]app.BlockEntry, error) {
	rows, err := r.pool.Query(ctx, `SELECT `+blockCols+` FROM blocklist
		WHERE ($1 = '' OR kind = $1) AND ($2 = '' OR value = $2) ORDER BY id DESC LIMIT $3`, kind, value, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (app.BlockEntry, error) { return scanBlock(row) })
}

// ---- audit ------------------------------------------------------------------

// auditChainLock serialises appends so ids are gap-free and each entry
// links to the one before it.
const auditChainLock = 0x0a0d17

func appendAudit(ctx context.Context, tx pgx.Tx, e *app.AuditEntry) error {
	if e == nil {
		return errors.New("audit entry required")
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, auditChainLock); err != nil {
		return err
	}
	var lastID int64
	prev := app.GenesisHash
	err := tx.QueryRow(ctx, `SELECT id, hash FROM admin_audit ORDER BY id DESC LIMIT 1`).Scan(&lastID, &prev)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	// Postgres keeps microseconds: seal the time that will be stored.
	e.CreatedAt = e.CreatedAt.UTC().Truncate(time.Microsecond)
	e.Seal(lastID+1, prev)
	_, err = tx.Exec(ctx, `INSERT INTO admin_audit (id, action, target_type, target_id, actor_id, via, client_ip, request_id,
		reason, before, after, created_at, prev_hash, hash) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)`,
		e.ID, e.Action, e.TargetType, e.TargetID, e.ActorID, e.Via, nullable(e.ClientIP), nullable(e.RequestID),
		e.Reason, jsonOrNil(e.Before), jsonOrNil(e.After), e.CreatedAt, e.PrevHash, e.Hash)
	return err
}

func nullable(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func jsonOrNil(b json.RawMessage) any {
	if len(b) == 0 {
		return nil
	}
	return []byte(b)
}

const auditCols = `id, action, target_type, target_id, actor_id, via, coalesce(client_ip, ''), coalesce(request_id, ''),
	reason, before, after, created_at, prev_hash, hash`

func scanAudit(row pgx.Row) (app.AuditEntry, error) {
	var e app.AuditEntry
	var before, after []byte
	err := row.Scan(&e.ID, &e.Action, &e.TargetType, &e.TargetID, &e.ActorID, &e.Via, &e.ClientIP, &e.RequestID,
		&e.Reason, &before, &after, &e.CreatedAt, &e.PrevHash, &e.Hash)
	e.Before, e.After = before, after
	e.CreatedAt = e.CreatedAt.UTC()
	return e, err
}

func (r *Repo) ListAudit(ctx context.Context, targetType, targetID string, limit int) ([]app.AuditEntry, error) {
	rows, err := r.pool.Query(ctx, `SELECT `+auditCols+` FROM admin_audit
		WHERE ($1 = '' OR target_type = $1) AND ($2 = '' OR target_id = $2) ORDER BY id DESC LIMIT $3`, targetType, targetID, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (app.AuditEntry, error) { return scanAudit(row) })
}

func (r *Repo) WalkAudit(ctx context.Context, fn func(app.AuditEntry) bool) error {
	rows, err := r.pool.Query(ctx, `SELECT `+auditCols+` FROM admin_audit ORDER BY id`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		e, err := scanAudit(rows)
		if err != nil {
			return err
		}
		if !fn(e) {
			return nil
		}
	}
	return rows.Err()
}

// ---- two-person refunds -----------------------------------------------------

const approvalCols = `id, order_id, requested_by, reason, status, decided_by, decision_note, created_at, decided_at, kind`

func (r *Repo) CreateRefundApproval(ctx context.Context, ra app.RefundApproval, audit *app.AuditEntry) error {
	err := pgxutil.WithTx(ctx, r.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO refund_approvals (`+approvalCols+`) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`,
			ra.ID, ra.OrderID, ra.RequestedBy, ra.Reason, ra.Status, ra.DecidedBy, ra.DecisionNote, ra.CreatedAt, ra.DecidedAt,
			approvalKind(ra.Kind)); err != nil {
			return err
		}
		return appendAudit(ctx, tx, audit)
	})
	if pgxutil.IsUniqueViolation(err) {
		return app.ErrDuplicate
	}
	return err
}

func approvalKind(k string) string {
	if k == "" {
		return app.ApprovalRefund
	}
	return k
}

func scanApproval(row pgx.Row) (app.RefundApproval, error) {
	var ra app.RefundApproval
	err := row.Scan(&ra.ID, &ra.OrderID, &ra.RequestedBy, &ra.Reason, &ra.Status, &ra.DecidedBy, &ra.DecisionNote,
		&ra.CreatedAt, &ra.DecidedAt, &ra.Kind)
	return ra, err
}

func (r *Repo) PendingRefundApproval(ctx context.Context, orderID uuid.UUID) (*app.RefundApproval, error) {
	return r.PendingApproval(ctx, orderID, app.ApprovalRefund)
}

func (r *Repo) PendingApproval(ctx context.Context, orderID uuid.UUID, kind string) (*app.RefundApproval, error) {
	ra, err := scanApproval(pgxutil.DB(ctx, r.pool).QueryRow(ctx,
		`SELECT `+approvalCols+` FROM refund_approvals WHERE order_id = $1 AND kind = $2 AND status = 'pending'`, orderID, kind))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &ra, nil
}

// ListApprovals pages two-person requests, newest first (cursor: id).
func (r *Repo) ListApprovals(ctx context.Context, q app.ApprovalQuery) ([]app.RefundApproval, error) {
	sql := `SELECT ` + approvalCols + ` FROM refund_approvals WHERE ($1 = '' OR status = $1) AND ($2 = '' OR kind = $2)
		AND ($3::uuid IS NULL OR order_id = $3) AND ($4::uuid IS NULL OR id < $4) ORDER BY id DESC LIMIT $5`
	rows, err := pgxutil.DB(ctx, r.pool).Query(ctx, sql, q.Status, q.Kind, q.OrderID, q.Cursor, q.Limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []app.RefundApproval
	for rows.Next() {
		ra, err := scanApproval(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, ra)
	}
	return out, rows.Err()
}

// decideApproval closes a pending request; it fails if someone decided it first.
func decideApproval(ctx context.Context, tx pgx.Tx, ra app.RefundApproval) error {
	tag, err := tx.Exec(ctx, `UPDATE refund_approvals SET status = $2, decided_by = $3, decision_note = $4, decided_at = $5
		WHERE id = $1 AND status = 'pending'`, ra.ID, ra.Status, ra.DecidedBy, ra.DecisionNote, ra.DecidedAt)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return app.ErrVersionConflict
	}
	return nil
}

func (r *Repo) DecideRefundApproval(ctx context.Context, ra app.RefundApproval, audit *app.AuditEntry) error {
	return pgxutil.WithTx(ctx, r.pool, func(tx pgx.Tx) error {
		if err := decideApproval(ctx, tx, ra); err != nil {
			return err
		}
		return appendAudit(ctx, tx, audit)
	})
}
