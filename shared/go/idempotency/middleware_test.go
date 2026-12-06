package idempotency

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func newHandler(calls *atomic.Int32, status int) http.Handler {
	store := NewMemoryStore()
	mw := Middleware(store, Options{Scope: func(r *http.Request) string { return r.Header.Get("X-User") }})
	return mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"n":` + string('0'+n) + `}`))
	}))
}

func do(h http.Handler, user, key, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", "/api/v1/orders", strings.NewReader(body))
	r.Header.Set("X-User", user)
	if key != "" {
		r.Header.Set(Header, key)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestReplaySameRequest(t *testing.T) {
	var calls atomic.Int32
	h := newHandler(&calls, 201)
	a := do(h, "u1", "k1", `{"q":1}`)
	b := do(h, "u1", "k1", `{"q":1}`)
	if calls.Load() != 1 {
		t.Fatalf("handler ran %d times", calls.Load())
	}
	if a.Code != 201 || b.Code != 201 || a.Body.String() != b.Body.String() || b.Header().Get(ReplayedHeader) != "true" {
		t.Fatalf("a=%d %s b=%d %s", a.Code, a.Body, b.Code, b.Body)
	}
}

func TestMismatchAndScopes(t *testing.T) {
	var calls atomic.Int32
	h := newHandler(&calls, 201)
	do(h, "u1", "k1", `{"q":1}`)
	if w := do(h, "u1", "k1", `{"q":2}`); w.Code != 409 || !strings.Contains(w.Body.String(), "IDEMPOTENCY_KEY_MISMATCH") {
		t.Fatalf("got %d %s", w.Code, w.Body)
	}
	if w := do(h, "u2", "k1", `{"q":2}`); w.Code != 201 {
		t.Fatalf("other user's key collided: %d", w.Code)
	}
}

func TestMissingKeyAnd5xxNotStored(t *testing.T) {
	var calls atomic.Int32
	if w := do(newHandler(&calls, 201), "u1", "", `{}`); w.Code != 400 {
		t.Fatalf("missing key: %d", w.Code)
	}
	h := newHandler(&calls, 503)
	do(h, "u1", "k", `{}`)
	do(h, "u1", "k", `{}`)
	if calls.Load() != 2 {
		t.Fatalf("5xx was cached; calls=%d", calls.Load())
	}
}

func TestInProgress(t *testing.T) {
	store := NewMemoryStore()
	if _, err := store.Reserve(t.Context(), "u1", "k", Hash("POST", "/api/v1/orders", []byte(`{}`)), DefaultTTL); err != nil {
		t.Fatal(err)
	}
	h := Middleware(store, Options{Scope: func(*http.Request) string { return "u1" }})(http.NotFoundHandler())
	if w := do(h, "u1", "k", `{}`); w.Code != 409 || !strings.Contains(w.Body.String(), CodeInProgressForTest) {
		t.Fatalf("got %d %s", w.Code, w.Body)
	}
}

const CodeInProgressForTest = "IDEMPOTENCY_REQUEST_IN_PROGRESS"
