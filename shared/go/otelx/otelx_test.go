package otelx

import (
	"context"
	"testing"
)

func TestTraceParentRoundTrip(t *testing.T) {
	shutdown, err := Setup(context.Background(), Config{ServiceName: "t"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = shutdown(context.Background()) }()
	ctx, span := Tracer("t").Start(context.Background(), "op")
	defer span.End()
	tp := TraceParent(ctx)
	if tp == "" {
		t.Fatal("empty traceparent")
	}
	ctx2 := ContextWithTraceParent(context.Background(), tp)
	if TraceParent(ctx2) != tp {
		t.Fatalf("round trip mismatch %s vs %s", TraceParent(ctx2), tp)
	}
}
