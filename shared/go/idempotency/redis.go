package idempotency

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/redis/go-redis/v9"
)

// RedisCache caches completed records for fast replays.
type RedisCache struct {
	Client *redis.Client
	Prefix string // default "idem:"
}

func (c RedisCache) k(scope, key string) string {
	p := c.Prefix
	if p == "" {
		p = "idem:"
	}
	return p + scope + ":" + key
}

func (c RedisCache) Get(ctx context.Context, scope, key string) (*Record, error) {
	b, err := c.Client.Get(ctx, c.k(scope, key)).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var r Record
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

func (c RedisCache) Set(ctx context.Context, r Record, ttl time.Duration) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return c.Client.Set(ctx, c.k(r.Scope, r.Key), b, ttl).Err()
}

// Tiered stores records in Primary (Postgres) and caches completed ones in
// Redis. Redis failures degrade to Postgres only; they never fail a request.
type Tiered struct {
	Primary PrimaryStore
	Cache   RedisCache
}

// PrimaryStore is a Store that can also read a record back.
type PrimaryStore interface {
	Store
	Get(ctx context.Context, scope, key string) (*Record, error)
}

func (t Tiered) Reserve(ctx context.Context, scope, key, hash string, ttl time.Duration) (*Record, error) {
	if r, err := t.Cache.Get(ctx, scope, key); err == nil && r != nil && r.Completed {
		return r, nil
	}
	return t.Primary.Reserve(ctx, scope, key, hash, ttl)
}

func (t Tiered) Complete(ctx context.Context, scope, key string, status int, ct string, body []byte, ttl time.Duration) error {
	if err := t.Primary.Complete(ctx, scope, key, status, ct, body, ttl); err != nil {
		return err
	}
	// Re-read from the primary so the cached record (incl. hash) is exact.
	if r, err := t.Primary.Get(ctx, scope, key); err == nil && r != nil {
		_ = t.Cache.Set(ctx, *r, ttl)
	}
	return nil
}

func (t Tiered) Release(ctx context.Context, scope, key string) error {
	return t.Primary.Release(ctx, scope, key)
}
