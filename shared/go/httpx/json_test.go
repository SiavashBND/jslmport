package httpx

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestDecodeJSON(t *testing.T) {
	type in struct {
		Name string `json:"name"`
	}
	var v in
	r := httptest.NewRequest("POST", "/", strings.NewReader(`{"name":"a"}`))
	if err := DecodeJSON(httptest.NewRecorder(), r, &v); err != nil || v.Name != "a" {
		t.Fatalf("err=%v v=%v", err, v)
	}
	for _, body := range []string{`{"nope":1}`, `{"name":"a"}{}`, `not json`} {
		r := httptest.NewRequest("POST", "/", strings.NewReader(body))
		if err := DecodeJSON(httptest.NewRecorder(), r, &v); err == nil {
			t.Errorf("expected error for %s", body)
		}
	}
}
