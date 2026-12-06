//go:build integration

package idempotency_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/siavashbnd/jslmport/shared/go/idempotency"
	"github.com/siavashbnd/jslmport/shared/go/internal/testinfra"
)

func TestPostgresAndRedisStore(t *testing.T) {
	pool := testinfra.Postgres(t, idempotency.PostgresSchema)
	rdb := redis.NewClient(&redis.Options{Addr: testinfra.Redis(t)})
	store := idempotency.Tiered{Primary: idempotency.PostgresStore{DB: pool}, Cache: idempotency.RedisCache{Client: rdb}}

	var calls atomic.Int32
	h := idempotency.Middleware(store, idempotency.Options{Scope: func(*http.Request) string { return "user-1" }})(
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			time.Sleep(50 * time.Millisecond)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"order_id":"o-1"}`))
		}))

	send := func(body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/api/v1/orders", strings.NewReader(body))
		r.Header.Set(idempotency.Header, "key-1")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}

	// Ten concurrent identical requests: exactly one executes.
	var wg sync.WaitGroup
	codes := make([]int, 10)
	for i := range codes {
		wg.Add(1)
		go func(i int) { defer wg.Done(); codes[i] = send(`{"quote_id":"q"}`).Code }(i)
	}
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatalf("handler executed %d times, want 1 (codes %v)", calls.Load(), codes)
	}
	for _, c := range codes {
		if c != http.StatusCreated && c != http.StatusConflict {
			t.Fatalf("unexpected code %d", c)
		}
	}

	// After completion: replay from cache/DB, mismatch -> 409.
	if w := send(`{"quote_id":"q"}`); w.Code != 201 || w.Header().Get(idempotency.ReplayedHeader) != "true" || w.Body.String() != `{"order_id":"o-1"}` {
		t.Fatalf("replay: %d %s", w.Code, w.Body)
	}
	if w := send(`{"quote_id":"other"}`); w.Code != 409 {
		t.Fatalf("mismatch: %d", w.Code)
	}
	if n, _ := rdb.Exists(context.Background(), "idem:user-1:key-1").Result(); n != 1 {
		t.Fatal("completed record not cached in redis")
	}

	// Redis down: Postgres alone still guarantees the replay.
	_ = rdb.Close()
	if w := send(`{"quote_id":"q"}`); w.Code != 201 || w.Header().Get(idempotency.ReplayedHeader) != "true" {
		t.Fatalf("replay without redis: %d", w.Code)
	}
	if calls.Load() != 1 {
		t.Fatalf("handler re-executed: %d", calls.Load())
	}
}

func TestPostgresStoreExpiryAndRelease(t *testing.T) {
	pool := testinfra.Postgres(t, idempotency.PostgresSchema)
	s := idempotency.PostgresStore{DB: pool}
	ctx := context.Background()
	if r, err := s.Reserve(ctx, "s", "k", "h1", time.Hour); err != nil || r != nil {
		t.Fatalf("first reserve: %v %v", r, err)
	}
	if err := s.Release(ctx, "s", "k"); err != nil {
		t.Fatal(err)
	}
	if r, _ := s.Reserve(ctx, "s", "k", "h2", time.Millisecond); r != nil {
		t.Fatal("released key not reclaimable")
	}
	time.Sleep(20 * time.Millisecond)
	if r, _ := s.Reserve(ctx, "s", "k", "h3", time.Hour); r != nil {
		t.Fatal("expired key not reclaimable")
	}
	if err := s.Complete(ctx, "s", "missing", 200, "", nil, time.Hour); !errors.Is(err, idempotency.ErrNotReserved) {
		t.Fatalf("complete missing: %v", err)
	}
}
