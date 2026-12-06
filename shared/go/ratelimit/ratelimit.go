// Package ratelimit implements fixed-window rate limiting in Redis.
package ratelimit

import (
	"context"
	"time"

	"github.com/redis/go-redis/v9"
)

// Limit is "Max requests per Window" for keys under Name.
type Limit struct {
	Name   string
	Max    int
	Window time.Duration
}

// Result of a check.
type Result struct {
	Allowed    bool
	Limit      Limit
	RetryAfter time.Duration
}

var script = redis.NewScript(`
local n = redis.call('INCR', KEYS[1])
if n == 1 then redis.call('PEXPIRE', KEYS[1], ARGV[1]) end
local ttl = redis.call('PTTL', KEYS[1])
if ttl < 0 then redis.call('PEXPIRE', KEYS[1], ARGV[1]); ttl = tonumber(ARGV[1]) end
return {n, ttl}
`)

// Limiter checks limits against Redis.
type Limiter struct {
	Client redis.Scripter
	Prefix string // default "rl:"
}

// Allow counts one hit for subject under each limit in order and stops at the
// first limit exceeded.
func (l *Limiter) Allow(ctx context.Context, subject string, limits ...Limit) (Result, error) {
	prefix := l.Prefix
	if prefix == "" {
		prefix = "rl:"
	}
	for _, lim := range limits {
		key := prefix + lim.Name + ":" + subject
		res, err := script.Run(ctx, l.Client, []string{key}, lim.Window.Milliseconds()).Int64Slice()
		if err != nil {
			return Result{}, err
		}
		if res[0] > int64(lim.Max) {
			return Result{Allowed: false, Limit: lim, RetryAfter: time.Duration(res[1]) * time.Millisecond}, nil
		}
	}
	return Result{Allowed: true}, nil
}
