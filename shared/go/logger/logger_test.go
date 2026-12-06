package logger

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	"github.com/siavashbnd/jslmport/shared/go/reqctx"
)

func TestLoggerFieldsAndMasking(t *testing.T) {
	var buf bytes.Buffer
	l := New("test-svc", "debug", &buf)
	ctx := reqctx.WithRequestID(context.Background(), "req-1")
	ctx = reqctx.WithCorrelationID(ctx, "corr-1")
	ctx = reqctx.WithOrderID(ctx, "ord-1")
	l.InfoContext(ctx, "hello", "phone", "+989121234567", "access_token", "secret", "amount", 1000)

	var m map[string]any
	if err := json.Unmarshal(buf.Bytes(), &m); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"service": "test-svc", "level": "info", "msg": "hello", "request_id": "req-1",
		"correlation_id": "corr-1", "order_id": "ord-1", "phone": "+98912***4567", "access_token": "[REDACTED]",
	}
	for k, v := range want {
		if m[k] != v {
			t.Errorf("%s = %v, want %v", k, m[k], v)
		}
	}
	if _, ok := m["ts"]; !ok {
		t.Error("missing ts")
	}
	if m["amount"].(float64) != 1000 {
		t.Error("amount altered")
	}
}

func TestParseLevel(t *testing.T) {
	if ParseLevel("WARN").String() != "WARN" || ParseLevel("x").String() != "INFO" {
		t.Fatal("bad level parsing")
	}
}
