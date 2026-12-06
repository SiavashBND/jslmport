package http

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/siavashbnd/jslmport/services/hello-service/internal/app"
	"github.com/siavashbnd/jslmport/shared/go/server"
)

func TestHelloEndpoint(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	r := server.NewRouter(log, nil)
	(&Handler{Svc: &app.Service{Log: log}}).Routes(r)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/hello?name=Ali", nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Hello, Ali!") || w.Header().Get("X-Request-ID") == "" {
		t.Fatalf("%d %s", w.Code, w.Body)
	}

	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/hello?name="+strings.Repeat("a", 70), nil))
	if w.Code != 400 || !strings.Contains(w.Body.String(), "VALIDATION_ERROR") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}

	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if w.Code != 200 {
		t.Fatal(w.Code)
	}
}
