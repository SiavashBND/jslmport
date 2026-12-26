package money

import (
	"encoding/json"
	"errors"
	"math"
	"testing"
)

func TestMoney(t *testing.T) {
	a, _ := New(1_250_000, IRR)
	b, _ := New(50_000, IRR)
	s, err := a.Add(b)
	if err != nil || s.Amount != 1_300_000 {
		t.Fatalf("add: %v %v", s, err)
	}
	if _, err := a.Add(Money{1, USD}); !errors.Is(err, ErrCurrencyMismatch) {
		t.Fatal("mismatch not detected")
	}
	if _, err := (Money{math.MaxInt64, IRR}).Add(Money{1, IRR}); !errors.Is(err, ErrOverflow) {
		t.Fatal("overflow not detected")
	}
	if _, err := New(1, "GBP"); !errors.Is(err, ErrUnknownCurrency) {
		t.Fatal("unknown currency accepted")
	}
	if (Money{12345, AFN}).String() != "123.45 AFN" || (Money{-5, USD}).String() != "-0.05 USD" || a.String() != "1250000 IRR" {
		t.Fatal("bad string")
	}
	j, _ := json.Marshal(a)
	if string(j) != `{"amount":1250000,"currency":"IRR"}` {
		t.Fatalf("json %s", j)
	}
	d, _ := a.Sub(b)
	if d.Amount != 1_200_000 {
		t.Fatal("sub")
	}
}

func TestFormat(t *testing.T) {
	ok := map[Money]string{
		{0, IRR}: "0", {12_500_000, IRR}: "1,250,000", {9_990, IRR}: "999", {10_000, IRR}: "1,000",
		{0, EUR}: "0.00", {5, EUR}: "0.05", {1250, EUR}: "12.50", {123_456_789, EUR}: "1,234,567.89",
	}
	for in, want := range ok {
		if got, err := Format(in); err != nil || got != want {
			t.Errorf("Format(%v) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []Money{{-10, IRR}, {12_345, IRR}, {-1, EUR}, {100, "XXX"}} {
		if got, err := Format(bad); err == nil {
			t.Errorf("Format(%v) = %q, want error", bad, got)
		}
	}
}
