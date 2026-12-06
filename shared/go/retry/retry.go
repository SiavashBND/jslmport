// Package retry implements exponential backoff with full jitter.
package retry

import (
	"context"
	"math/rand/v2"
	"time"
)

// Policy describes how often and how long to retry.
type Policy struct {
	MaxRetries int           // retries after the first attempt
	BaseDelay  time.Duration // delay before the first retry (before jitter)
	MaxDelay   time.Duration // cap for any single delay
}

// Default: 3 retries, 200ms base, 5s cap.
var Default = Policy{MaxRetries: 3, BaseDelay: 200 * time.Millisecond, MaxDelay: 5 * time.Second}

// Backoff returns the delay before retry number attempt (1-based) using
// "full jitter": rand(0, min(max, base*2^(attempt-1))).
func (p Policy) Backoff(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	d := p.BaseDelay << (attempt - 1)
	if d <= 0 || d > p.MaxDelay {
		d = p.MaxDelay
	}
	if d <= 0 {
		return 0
	}
	return time.Duration(rand.Int64N(int64(d) + 1)) //nolint:gosec // jitter, not security-sensitive
}

// Retryable lets errors declare whether another attempt may succeed.
type Retryable interface{ Retryable() bool }

// IsRetryable reports whether err opts in to retries.
func IsRetryable(err error) bool {
	r, ok := err.(Retryable)
	return ok && r.Retryable()
}

// Do calls fn until it succeeds, returns a non-retryable error (as decided by
// shouldRetry), the retries are exhausted or ctx is done.
func Do(ctx context.Context, p Policy, shouldRetry func(error) bool, fn func(ctx context.Context) error) error {
	var err error
	for attempt := 0; ; attempt++ {
		if err = fn(ctx); err == nil || attempt >= p.MaxRetries || !shouldRetry(err) {
			return err
		}
		t := time.NewTimer(p.Backoff(attempt + 1))
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
	}
}
