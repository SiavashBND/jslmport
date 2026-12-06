package retry

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestBackoffBounds(t *testing.T) {
	p := Policy{MaxRetries: 5, BaseDelay: 100 * time.Millisecond, MaxDelay: time.Second}
	for attempt := 1; attempt <= 10; attempt++ {
		for i := 0; i < 50; i++ {
			d := p.Backoff(attempt)
			upper := p.BaseDelay << (attempt - 1)
			if upper > p.MaxDelay || upper <= 0 {
				upper = p.MaxDelay
			}
			if d < 0 || d > upper {
				t.Fatalf("attempt %d: %v out of [0,%v]", attempt, d, upper)
			}
		}
	}
}

type tempErr struct{}

func (tempErr) Error() string   { return "temp" }
func (tempErr) Retryable() bool { return true }

func TestDo(t *testing.T) {
	p := Policy{MaxRetries: 3, BaseDelay: time.Millisecond, MaxDelay: 2 * time.Millisecond}
	calls := 0
	err := Do(context.Background(), p, IsRetryable, func(context.Context) error { calls++; return tempErr{} })
	if calls != 4 || err == nil {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
	calls = 0
	_ = Do(context.Background(), p, IsRetryable, func(context.Context) error { calls++; return errors.New("perm") })
	if calls != 1 {
		t.Fatalf("non-retryable retried: %d", calls)
	}
	calls = 0
	err = Do(context.Background(), p, IsRetryable, func(context.Context) error {
		calls++
		if calls < 3 {
			return tempErr{}
		}
		return nil
	})
	if err != nil || calls != 3 {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
}
