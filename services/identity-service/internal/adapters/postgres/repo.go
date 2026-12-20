// Package postgres implements app.Repository on the identity database.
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

	"github.com/siavashbnd/jslmport/services/identity-service/internal/app"
	"github.com/siavashbnd/jslmport/services/identity-service/internal/domain"
	"github.com/siavashbnd/jslmport/shared/go/apperr"
	"github.com/siavashbnd/jslmport/shared/go/events"
	"github.com/siavashbnd/jslmport/shared/go/outbox"
	"github.com/siavashbnd/jslmport/shared/go/pgxutil"
)

// Repo is the pool-backed repository; Tx hands out a transaction-bound copy.
type Repo struct {
	queries
	pool *pgxpool.Pool
}

func New(pool *pgxpool.Pool) *Repo { return &Repo{queries: queries{db: pool}, pool: pool} }

var _ app.Repository = (*Repo)(nil)

func (r *Repo) Tx(ctx context.Context, fn func(app.TxRepo) error) error {
	return pgxutil.WithTx(ctx, r.pool, func(tx pgx.Tx) error { return fn(&queries{db: tx}) })
}

type queries struct{ db pgxutil.DBTX }

func (q *queries) user(ctx context.Context, where string, arg any) (*domain.User, error) {
	var u domain.User
	err := q.db.QueryRow(ctx, `SELECT id, phone_e164, status, country_code, created_at FROM users WHERE `+where, arg).
		Scan(&u.ID, &u.Phone, &u.Status, &u.CountryCode, &u.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &u, err
}

func (q *queries) UserByPhone(ctx context.Context, phone string) (*domain.User, error) {
	return q.user(ctx, "phone_e164 = $1", phone)
}

func (q *queries) UserByID(ctx context.Context, id uuid.UUID) (*domain.User, error) {
	return q.user(ctx, "id = $1", id)
}

// ListUsers pages users newest first (admin panel, read only).
func (q *queries) ListUsers(ctx context.Context, after *app.UserCursor, limit int) ([]domain.User, error) {
	var curAt *time.Time
	var curID *uuid.UUID
	if after != nil {
		curAt, curID = &after.CreatedAt, &after.ID
	}
	rows, err := q.db.Query(ctx, `SELECT id, phone_e164, status, country_code, created_at FROM users
		WHERE $1::timestamptz IS NULL OR (created_at, id) < ($1, $2) ORDER BY created_at DESC, id DESC LIMIT $3`, curAt, curID, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (domain.User, error) {
		var u domain.User
		err := row.Scan(&u.ID, &u.Phone, &u.Status, &u.CountryCode, &u.CreatedAt)
		return u, err
	})
}

func (q *queries) CreateUser(ctx context.Context, u domain.User) error {
	_, err := q.db.Exec(ctx, `INSERT INTO users (id, phone_e164, status, country_code, created_at, updated_at) VALUES ($1,$2,$3,$4,$5,$5)`,
		u.ID, u.Phone, u.Status, u.CountryCode, u.CreatedAt)
	if pgxutil.IsUniqueViolation(err) {
		// Concurrent first login with the same number; the client can retry.
		return apperr.Conflict("user is being registered, retry").Wrap(err)
	}
	return err
}

func (q *queries) AssignRole(ctx context.Context, userID uuid.UUID, role string) error {
	tag, err := q.db.Exec(ctx, `INSERT INTO user_roles (user_id, role_id) SELECT $1, id FROM roles WHERE code = $2 ON CONFLICT DO NOTHING`, userID, role)
	if err == nil && tag.RowsAffected() == 0 {
		var exists bool
		if err := q.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM roles WHERE code = $1)`, role).Scan(&exists); err == nil && !exists {
			return fmt.Errorf("unknown role %q", role)
		}
	}
	return err
}

func (q *queries) RolesAndPermissions(ctx context.Context, userID uuid.UUID) (roles, perms []string, err error) {
	err = q.db.QueryRow(ctx, `
		SELECT COALESCE(array_agg(DISTINCT r.code) FILTER (WHERE r.code IS NOT NULL), '{}'),
		       COALESCE(array_agg(DISTINCT p.code) FILTER (WHERE p.code IS NOT NULL), '{}')
		  FROM user_roles ur
		  JOIN roles r ON r.id = ur.role_id
		  LEFT JOIN role_permissions rp ON rp.role_id = r.id
		  LEFT JOIN permissions p ON p.id = rp.permission_id
		 WHERE ur.user_id = $1`, userID).Scan(&roles, &perms)
	return roles, perms, err
}

func (q *queries) UpsertDevice(ctx context.Context, userID uuid.UUID, in domain.DeviceInput) (domain.Device, error) {
	d := domain.Device{UserID: userID, DeviceID: in.DeviceID, Name: in.Name, Platform: in.Platform}
	err := q.db.QueryRow(ctx, `
		INSERT INTO devices (id, user_id, device_id, name, platform) VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (user_id, device_id) DO UPDATE
		   SET name = EXCLUDED.name, platform = EXCLUDED.platform, last_seen_at = now()
		RETURNING id`, uuid.Must(uuid.NewV7()), userID, in.DeviceID, in.Name, in.Platform).Scan(&d.ID)
	return d, err
}

func (q *queries) CreateSession(ctx context.Context, s domain.Session, refreshHash string) error {
	if _, err := q.db.Exec(ctx, `INSERT INTO sessions (id, user_id, device_id, refresh_token_hash, expires_at) VALUES ($1,$2,$3,$4,$5)`,
		s.ID, s.UserID, s.DeviceID, refreshHash, s.ExpiresAt); err != nil {
		return err
	}
	_, err := q.db.Exec(ctx, `INSERT INTO refresh_tokens (token_hash, session_id, expires_at) VALUES ($1,$2,$3)`, refreshHash, s.ID, s.ExpiresAt)
	return err
}

func (q *queries) RefreshTokenForUpdate(ctx context.Context, hash string) (*domain.RefreshToken, *domain.Session, error) {
	var t domain.RefreshToken
	var s domain.Session
	err := q.db.QueryRow(ctx, `
		SELECT t.token_hash, t.session_id, t.expires_at, t.used_at,
		       s.id, s.user_id, s.device_id, s.expires_at, s.revoked_at
		  FROM refresh_tokens t JOIN sessions s ON s.id = t.session_id
		 WHERE t.token_hash = $1
		   FOR UPDATE`, hash).
		Scan(&t.Hash, &t.SessionID, &t.ExpiresAt, &t.UsedAt, &s.ID, &s.UserID, &s.DeviceID, &s.ExpiresAt, &s.RevokedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	return &t, &s, nil
}

func (q *queries) MarkRefreshUsed(ctx context.Context, hash string) error {
	_, err := q.db.Exec(ctx, `UPDATE refresh_tokens SET used_at = now() WHERE token_hash = $1`, hash)
	return err
}

func (q *queries) RotateRefresh(ctx context.Context, sessionID uuid.UUID, newHash string, expiresAt time.Time) error {
	if _, err := q.db.Exec(ctx, `INSERT INTO refresh_tokens (token_hash, session_id, expires_at) VALUES ($1,$2,$3)`, newHash, sessionID, expiresAt); err != nil {
		return err
	}
	_, err := q.db.Exec(ctx, `UPDATE sessions SET refresh_token_hash = $2, expires_at = $3, last_refreshed_at = now() WHERE id = $1`,
		sessionID, newHash, expiresAt)
	return err
}

func (q *queries) RevokeSession(ctx context.Context, sessionID uuid.UUID, reason string) error {
	_, err := q.db.Exec(ctx, `UPDATE sessions SET revoked_at = now(), revoke_reason = $2 WHERE id = $1 AND revoked_at IS NULL`, sessionID, reason)
	return err
}

func (q *queries) GetProfile(ctx context.Context, userID uuid.UUID) (*domain.Profile, error) {
	p := domain.Profile{UserID: userID}
	var prefs []byte
	err := q.db.QueryRow(ctx, `SELECT full_name, language, notification_prefs FROM profile.profiles WHERE user_id = $1`, userID).
		Scan(&p.FullName, &p.Language, &prefs)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(prefs, &p.NotificationPrefs); err != nil {
		return nil, err
	}
	return &p, nil
}

func (q *queries) SaveProfile(ctx context.Context, p domain.Profile) error {
	prefs, err := json.Marshal(p.NotificationPrefs)
	if err != nil {
		return err
	}
	_, err = q.db.Exec(ctx, `
		INSERT INTO profile.profiles (user_id, full_name, language, notification_prefs) VALUES ($1,$2,$3,$4)
		ON CONFLICT (user_id) DO UPDATE
		   SET full_name = EXCLUDED.full_name, language = EXCLUDED.language,
		       notification_prefs = EXCLUDED.notification_prefs, updated_at = now()`,
		p.UserID, p.FullName, p.Language, prefs)
	return err
}

func (q *queries) ListAddresses(ctx context.Context, userID uuid.UUID) ([]domain.Address, error) {
	rows, err := q.db.Query(ctx, `
		SELECT id, user_id, label, country_code, province, city, line1, postal_code, created_at
		  FROM profile.addresses WHERE user_id = $1 ORDER BY created_at, id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.Address{}
	for rows.Next() {
		var a domain.Address
		if err := rows.Scan(&a.ID, &a.UserID, &a.Label, &a.CountryCode, &a.Province, &a.City, &a.Line1, &a.PostalCode, &a.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (q *queries) CountAddresses(ctx context.Context, userID uuid.UUID) (int, error) {
	var n int
	// Lock the user's rows to serialize concurrent inserts against the limit.
	err := q.db.QueryRow(ctx, `SELECT count(*) FROM (SELECT 1 FROM profile.addresses WHERE user_id = $1 FOR UPDATE) a`, userID).Scan(&n)
	return n, err
}

func (q *queries) CreateAddress(ctx context.Context, a domain.Address) error {
	_, err := q.db.Exec(ctx, `
		INSERT INTO profile.addresses (id, user_id, label, country_code, province, city, line1, postal_code, created_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
		a.ID, a.UserID, a.Label, a.CountryCode, a.Province, a.City, a.Line1, a.PostalCode, a.CreatedAt)
	return err
}

func (q *queries) Enqueue(ctx context.Context, routingKey string, env events.Envelope) error {
	return outbox.Insert(ctx, q.db, routingKey, env)
}
