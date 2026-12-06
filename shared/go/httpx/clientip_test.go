package httpx

import (
	"net/http/httptest"
	"testing"
)

func TestClientIP(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "10.0.0.5:1234"
	if ClientIP(r) != "10.0.0.5" {
		t.Fatal(ClientIP(r))
	}
	r.Header.Set("X-Forwarded-For", "5.6.7.8, 10.0.0.1")
	if ClientIP(r) != "5.6.7.8" {
		t.Fatal(ClientIP(r))
	}
	r.Header.Set("X-Real-IP", "1.2.3.4")
	if ClientIP(r) != "1.2.3.4" {
		t.Fatal(ClientIP(r))
	}
	r.Header.Set("X-Real-IP", "garbage")
	if ClientIP(r) != "5.6.7.8" {
		t.Fatal(ClientIP(r))
	}
}
