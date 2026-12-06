package events

import (
	"context"
	"encoding/json"
	"os"
	"sort"
	"testing"
)

// The Go envelope must match contracts/events/envelope.json exactly.
func TestEnvelopeMatchesContract(t *testing.T) {
	raw, err := os.ReadFile("../../../contracts/events/envelope.json")
	if err != nil {
		t.Skipf("contract not found: %v", err)
	}
	var schema struct {
		Required   []string                   `json:"required"`
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatal(err)
	}
	env, err := New(context.Background(), "order-service", "OrderCreated", 1, "agg-1", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	env.TraceParent = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	b, _ := json.Marshal(env)
	var got map[string]any
	_ = json.Unmarshal(b, &got)

	keys := func(m map[string]json.RawMessage) []string {
		out := make([]string, 0, len(m))
		for k := range m {
			out = append(out, k)
		}
		sort.Strings(out)
		return out
	}
	gotKeys := make([]string, 0, len(got))
	for k := range got {
		gotKeys = append(gotKeys, k)
	}
	sort.Strings(gotKeys)
	if want := keys(schema.Properties); len(want) != len(gotKeys) {
		t.Fatalf("envelope fields %v, contract %v", gotKeys, want)
	}
	for _, r := range schema.Required {
		if _, ok := got[r]; !ok {
			t.Errorf("required field %q missing from Go envelope", r)
		}
	}
	for _, k := range gotKeys {
		if _, ok := schema.Properties[k]; !ok {
			t.Errorf("Go envelope field %q not in contract", k)
		}
	}
}
