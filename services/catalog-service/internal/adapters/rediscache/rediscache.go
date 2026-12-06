// Package rediscache implements app.Cache on Redis with generation-based
// invalidation: every key embeds the current generation, and Invalidate
// bumps it, so all earlier entries become unreachable at once and expire on
// their own TTL.
package rediscache

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

const genKey = "catalog:cache:gen"

type Cache struct {
	Client redis.Cmdable
	TTL    time.Duration // default 5m (CLAUDE.md §2.2)
}

func (c *Cache) ttl() time.Duration {
	if c.TTL <= 0 {
		return 5 * time.Minute
	}
	return c.TTL
}

func (c *Cache) key(ctx context.Context, k string) (string, error) {
	gen, err := c.Client.Get(ctx, genKey).Int64()
	if err != nil && !errors.Is(err, redis.Nil) {
		return "", err
	}
	return "catalog:v" + strconv.FormatInt(gen, 10) + ":" + k, nil
}

// Get resolves k against the current generation once and returns that
// resolved key; Set must be given the same key. Resolving the generation
// before reading the database means data loaded before a concurrent write is
// stored under the old generation, never the new one.
func (c *Cache) Get(ctx context.Context, k string, dst any) (string, bool, error) {
	key, err := c.key(ctx, k)
	if err != nil {
		return "", false, err
	}
	b, err := c.Client.Get(ctx, key).Bytes()
	if errors.Is(err, redis.Nil) {
		return key, false, nil
	}
	if err != nil {
		return "", false, err
	}
	return key, true, json.Unmarshal(b, dst)
}

func (c *Cache) Set(ctx context.Context, key string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return c.Client.Set(ctx, key, b, c.ttl()).Err()
}

func (c *Cache) Invalidate(ctx context.Context) error {
	return c.Client.Incr(ctx, genKey).Err()
}
