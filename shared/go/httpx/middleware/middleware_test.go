package middleware

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/siavashbnd/jslmport/shared/go/reqctx"
)

func TestRequestIDGeneratedAndPropagated(t *testing.T) {
	var seen, corr string
	h := RequestID(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = reqctx.RequestID(r.Context())
		corr = reqctx.CorrelationID(r.Context())
	}))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
	if seen == "" || w.Header().Get("X-Request-ID") != seen || corr != seen {
		t.Fatalf("seen=%q corr=%q header=%q", seen, corr, w.Header().Get("X-Request-ID"))
	}

	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("X-Request-ID", "abc-123")
	r.Header.Set("X-Correlation-ID", "corr-9")
	h.ServeHTTP(httptest.NewRecorder(), r)
	if seen != "abc-123" || corr != "corr-9" {
		t.Fatalf("seen=%q corr=%q", seen, corr)
	}

	r = httptest.NewRequest("GET", "/", nil)
	r.Header.Set("X-Request-ID", "bad\nvalue")
	h.ServeHTTP(httptest.NewRecorder(), r)
	if seen == "bad\nvalue" {
		t.Fatal("unsanitized id accepted")
	}
}

func TestRecovererAndObserve(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	r := chi.NewRouter()
	r.Use(Recoverer(log), Observe(log))
	r.Get("/boom/{id}", func(http.ResponseWriter, *http.Request) { panic("x") })
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("GET", "/boom/1", nil))
	if w.Code != 500 {
		t.Fatalf("status %d", w.Code)
	}
}
