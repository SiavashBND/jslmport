package httpclient

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/siavashbnd/jslmport/shared/go/reqctx"
	"github.com/siavashbnd/jslmport/shared/go/retry"
)

var fast = retry.Policy{MaxRetries: 3, BaseDelay: time.Millisecond, MaxDelay: 2 * time.Millisecond}

func TestRetriesIdempotentRequestsAndPropagatesIDs(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if r.Header.Get("X-Request-ID") != "rid-1" || r.Header.Get("X-Correlation-ID") != "cid-1" {
			t.Errorf("ids not propagated: %v", r.Header)
		}
		if b, _ := io.ReadAll(r.Body); string(b) != `{"a":1}` {
			t.Errorf("body not replayed: %q", b)
		}
		if n < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()

	c := New(Options{Retry: fast})
	ctx := reqctx.WithCorrelationID(reqctx.WithRequestID(context.Background(), "rid-1"), "cid-1")
	req, _ := NewJSONRequest(ctx, http.MethodPost, srv.URL, []byte(`{"a":1}`))
	req.Header.Set("Idempotency-Key", "k1")
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated || calls.Load() != 3 {
		t.Fatalf("status=%d calls=%d", resp.StatusCode, calls.Load())
	}
}

func TestDoesNotRetryUnsafePost(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	req, _ := NewJSONRequest(context.Background(), http.MethodPost, srv.URL, []byte(`{}`))
	resp, err := New(Options{Retry: fast}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if calls.Load() != 1 {
		t.Fatalf("POST without Idempotency-Key retried %d times", calls.Load())
	}
}

func TestDoesNotRetry4xx(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv.Close()
	req, _ := NewJSONRequest(context.Background(), http.MethodGet, srv.URL, nil)
	resp, _ := New(Options{Retry: fast}).Do(req)
	resp.Body.Close()
	if calls.Load() != 1 {
		t.Fatalf("calls=%d", calls.Load())
	}
}
