package idempotency

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/siavashbnd/jslmport/shared/go/pgxutil"
)

// PostgresSchema is the DDL each service copies into its own migrations.
const PostgresSchema = `
CREATE TABLE IF NOT EXISTS idempotency_keys (
    scope         text        NOT NULL,
    key           text        NOT NULL,
    request_hash  text        NOT NULL,
    completed     boolean     NOT NULL DEFAULT false,
    status_code   int,
    content_type  text,
    response_body bytea,
    created_at    timestamptz NOT NULL DEFAULT now(),
    expires_at    timestamptz NOT NULL,
    PRIMARY KEY (scope, key)
);
CREATE INDEX IF NOT EXISTS idempotency_keys_expires_at_idx ON idempotency_keys (expires_at);
`

// PostgresStore keeps records in the service's own database.
type PostgresStore struct{ DB pgxutil.DBTX }

func (s PostgresStore) Reserve(ctx context.Context, scope, key, hash string, ttl time.Duration) (*Record, error) {
	// Claim the key, or take over an expired record, in a single statement.
	tag, err := s.DB.Exec(ctx, `
		INSERT INTO idempotency_keys (scope, key, request_hash, expires_at)
		VALUES ($1, $2, $3, now() + $4::interval)
		ON CONFLICT (scope, key) DO UPDATE
		   SET request_hash = EXCLUDED.request_hash, completed = false, status_code = NULL,
		       content_type = NULL, response_body = NULL, created_at = now(), expires_at = EXCLUDED.expires_at
		 WHERE idempotency_keys.expires_at < now()`,
		scope, key, hash, ttl.String())
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() == 1 {
		return nil, nil
	}
	r, err := s.Get(ctx, scope, key)
	if err != nil {
		return nil, err
	}
	if r == nil {
		// Released concurrently; try to claim it again.
		return s.Reserve(ctx, scope, key, hash, ttl)
	}
	return r, nil
}

// Get returns the live (non-expired) record for (scope,key), or nil.
func (s PostgresStore) Get(ctx context.Context, scope, key string) (*Record, error) {
	var r Record
	var status *int
	var ct *string
	err := s.DB.QueryRow(ctx, `
		SELECT scope, key, request_hash, completed, status_code, content_type, response_body, created_at
		  FROM idempotency_keys WHERE scope = $1 AND key = $2 AND expires_at >= now()`, scope, key).
		Scan(&r.Scope, &r.Key, &r.RequestHash, &r.Completed, &status, &ct, &r.Body, &r.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if status != nil {
		r.StatusCode = *status
	}
	if ct != nil {
		r.ContentType = *ct
	}
	return &r, nil
}

func (s PostgresStore) Complete(ctx context.Context, scope, key string, status int, ct string, body []byte, ttl time.Duration) error {
	tag, err := s.DB.Exec(ctx, `
		UPDATE idempotency_keys
		   SET completed = true, status_code = $3, content_type = $4, response_body = $5,
		       expires_at = now() + $6::interval
		 WHERE scope = $1 AND key = $2`, scope, key, status, ct, body, ttl.String())
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotReserved
	}
	return nil
}

func (s PostgresStore) Release(ctx context.Context, scope, key string) error {
	_, err := s.DB.Exec(ctx, `DELETE FROM idempotency_keys WHERE scope = $1 AND key = $2 AND NOT completed`, scope, key)
	return err
}

// PurgeExpired deletes expired records; run it periodically.
func (s PostgresStore) PurgeExpired(ctx context.Context) (int64, error) {
	tag, err := s.DB.Exec(ctx, `DELETE FROM idempotency_keys WHERE expires_at < now()`)
	return tag.RowsAffected(), err
}
