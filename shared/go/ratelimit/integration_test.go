//go:build integration

package ratelimit_test

import (
	"context"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/siavashbnd/jslmport/shared/go/ratelimit"
	"github.com/siavashbnd/jslmport/shared/go/testinfra"
)

func TestLimiter(t *testing.T) {
	rdb := redis.NewClient(&redis.Options{Addr: testinfra.Redis(t)})
	l := &ratelimit.Limiter{Client: rdb}
	ctx := context.Background()
	short := ratelimit.Limit{Name: "short", Max: 1, Window: 300 * time.Millisecond}
	long := ratelimit.Limit{Name: "long", Max: 3, Window: time.Hour}

	if r, _ := l.Allow(ctx, "a", short, long); !r.Allowed {
		t.Fatal("first denied")
	}
	r, _ := l.Allow(ctx, "a", short, long)
	if r.Allowed || r.Limit.Name != "short" || r.RetryAfter <= 0 || r.RetryAfter > 300*time.Millisecond {
		t.Fatalf("second: %+v", r)
	}
	if r, _ := l.Allow(ctx, "b", short, long); !r.Allowed {
		t.Fatal("other subject denied")
	}
	time.Sleep(350 * time.Millisecond)
	if r, _ := l.Allow(ctx, "a", short, long); !r.Allowed {
		t.Fatal("after window denied")
	}
	// Hits counted by "long" so far: 2 (the denied second call stopped at "short").
	time.Sleep(350 * time.Millisecond)
	if r, _ := l.Allow(ctx, "a", short, long); !r.Allowed {
		t.Fatal("third counted hit denied")
	}
	time.Sleep(350 * time.Millisecond)
	if r, _ := l.Allow(ctx, "a", short, long); r.Allowed || r.Limit.Name != "long" {
		t.Fatalf("hourly limit not enforced: %+v", r)
	}
}
