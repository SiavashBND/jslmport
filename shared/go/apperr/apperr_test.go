package apperr

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/siavashbnd/jslmport/shared/go/reqctx"
)

func TestWriteKnownError(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r = r.WithContext(reqctx.WithRequestID(r.Context(), "rid"))
	w := httptest.NewRecorder()
	Write(w, r, BusinessRule("QUOTE_EXPIRED", "quote expired"))
	if w.Code != 422 {
		t.Fatalf("status %d", w.Code)
	}
	var b map[string]map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &b)
	if b["error"]["code"] != "QUOTE_EXPIRED" || b["error"]["request_id"] != "rid" || b["error"]["details"] == nil {
		t.Fatalf("body %s", w.Body.String())
	}
}

func TestWriteUnknownErrorHidesCause(t *testing.T) {
	w := httptest.NewRecorder()
	Write(w, httptest.NewRequest(http.MethodGet, "/", nil), errors.New("db password=xyz leaked"))
	if w.Code != 500 {
		t.Fatalf("status %d", w.Code)
	}
	var b map[string]map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &b)
	if b["error"]["message"] != "internal error" || b["error"]["code"] != CodeInternal {
		t.Fatalf("body %s", w.Body.String())
	}
}

func TestIsAndWrap(t *testing.T) {
	err := fmt.Errorf("ctx: %w", NotFound("order").Wrap(errors.New("no rows")))
	if !errors.Is(err, NotFound("")) {
		t.Fatal("expected match by code")
	}
	if errors.Is(err, Conflict("")) {
		t.Fatal("unexpected match")
	}
	if e := InvalidTransition("Paid", "Created"); e.Status != 409 || e.Details["from"] != "Paid" {
		t.Fatal("bad invalid transition")
	}
}
