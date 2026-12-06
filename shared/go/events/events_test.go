package events

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/siavashbnd/jslmport/shared/go/reqctx"
)

func TestNewEnvelope(t *testing.T) {
	ctx := reqctx.WithCorrelationID(context.Background(), "corr-1")
	e, err := New(ctx, "payment-service", "PaymentSucceeded", 1, "pay-1", map[string]any{"amount": 10})
	if err != nil {
		t.Fatal(err)
	}
	if e.CorrelationID != "corr-1" || e.EventID.String() == "" || string(e.Payload) != `{"amount":10}` {
		t.Fatalf("%+v", e)
	}
	b, _ := json.Marshal(e)
	var back Envelope
	if err := json.Unmarshal(b, &back); err != nil || back.Validate() != nil || back.EventID != e.EventID {
		t.Fatalf("round trip: %v", err)
	}
	e2, _ := New(context.Background(), "p", "X", 1, "agg-9", struct{}{})
	if e2.CorrelationID != "agg-9" {
		t.Fatal("correlation fallback")
	}
	if (Envelope{}).Validate() == nil {
		t.Fatal("empty envelope validated")
	}
}

func TestRoutingKey(t *testing.T) {
	cases := map[[2]string]string{
		{"payment", "PaymentSucceeded"}:     "payment.payment_succeeded",
		{"provider", "SupplierOrderFailed"}: "provider.supplier_order_failed",
		{"identity", "UserRegistered"}:      "identity.user_registered",
	}
	for in, want := range cases {
		if got := RoutingKey(in[0], in[1]); got != want {
			t.Errorf("%v -> %s want %s", in, got, want)
		}
	}
}
