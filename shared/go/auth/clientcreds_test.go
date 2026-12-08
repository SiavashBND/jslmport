package auth

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestClientCredentialsCachesAndRenews(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in map[string]any
		_ = json.NewDecoder(r.Body).Decode(&in)
		if in["client_secret"] != "s3cret" {
			w.WriteHeader(401)
			return
		}
		n := calls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": fmt.Sprintf("t%d", n), "expires_in": 100})
	}))
	defer srv.Close()
	now := time.Unix(1000, 0)
	c := &ClientCredentials{URL: srv.URL, ClientID: "order-service", ClientSecret: "s3cret", Now: func() time.Time { return now }}
	ctx := context.Background()
	a, err := c.Token(ctx)
	if err != nil || a != "t1" {
		t.Fatal(a, err)
	}
	now = now.Add(79 * time.Second)
	if b, _ := c.Token(ctx); b != "t1" {
		t.Fatal("should reuse cached token", b)
	}
	now = now.Add(2 * time.Second)
	if b, _ := c.Token(ctx); b != "t2" {
		t.Fatal("should renew after 80% of lifetime", b)
	}
	c.Invalidate()
	if b, _ := c.Token(ctx); b != "t3" {
		t.Fatal("should fetch after invalidate", b)
	}
	bad := &ClientCredentials{URL: srv.URL, ClientID: "x", ClientSecret: "nope"}
	if _, err := bad.Token(ctx); err == nil {
		t.Fatal("expected error")
	}
}
