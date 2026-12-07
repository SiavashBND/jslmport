package domain

import (
	"errors"
	"math/big"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/siavashbnd/jslmport/shared/go/money"
)

var t0 = time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)

func afnToIRR(rate string) FxRate {
	return FxRate{ID: uuid.New(), Base: "AFN", Quote: "IRR", Rate: rate, Source: "manual:test",
		ValidFrom: t0.Add(-time.Hour), ValidUntil: t0.Add(time.Hour)}
}

func ptr[T any](v T) *T { return &v }

func TestCompute(t *testing.T) {
	face := money.Money{Amount: 10000, Currency: "AFN"} // 100 AFN
	cases := []struct {
		name  string
		rate  string
		rule  *Rule
		round int64
		want  Breakdown
	}{
		{
			name: "no rule, no rounding", rate: "14000", round: 1,
			want: Breakdown{BasePrice: irr(1400000), Margin: irr(0), Fee: irr(0), Discount: irr(0), Rounding: irr(0), Total: irr(1400000)},
		},
		{
			// 100 AFN × 14000.5 = 1,400,050; margin 5% = 70,002.5 → 70,003 (half up);
			// + fee 50,000 = 1,520,053 → rounded up to 1,521,000.
			name: "margin, fee, rounding", rate: "14000.5", round: 1000,
			rule: &Rule{MarginBPS: 500, FixedFee: &money.Money{Amount: 50000, Currency: "IRR"}},
			want: Breakdown{BasePrice: irr(1400050), Margin: irr(70003), Fee: irr(50000), Discount: irr(0), Rounding: irr(947), Total: irr(1521000)},
		},
		{
			name: "discount and fee in face currency", rate: "14000", round: 1000,
			rule: &Rule{MarginBPS: 300, DiscountBPS: 100, FixedFee: &money.Money{Amount: 500, Currency: "AFN"}}, // 5 AFN
			// base 1,400,000; margin 42,000; fee 70,000; discount 14,000 → 1,498,000 (already a multiple).
			want: Breakdown{BasePrice: irr(1400000), Margin: irr(42000), Fee: irr(70000), Discount: irr(14000), Rounding: irr(0), Total: irr(1498000)},
		},
		{
			// 100 AFN × 0.12345678 = 12.345678 rials → 12 (half up), then up to 1000.
			name: "fractions round half up", rate: "0.12345678", round: 1000,
			want: Breakdown{BasePrice: irr(12), Margin: irr(0), Fee: irr(0), Discount: irr(0), Rounding: irr(988), Total: irr(1000)},
		},
	}
	for _, c := range cases {
		got, err := Compute(face, afnToIRR(c.rate), c.rule, c.round)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		c.want.FxSource = "manual:test"
		r, _ := ParseRate(c.rate)
		c.want.FxRate = FormatRate(r)
		if got != c.want {
			t.Errorf("%s:\n got  %+v\n want %+v", c.name, got, c.want)
		}
		// The breakdown always adds up.
		if sum := got.BasePrice.Amount + got.Margin.Amount + got.Fee.Amount - got.Discount.Amount + got.Rounding.Amount; sum != got.Total.Amount {
			t.Errorf("%s: breakdown sums to %d, total %d", c.name, sum, got.Total.Amount)
		}
	}
}

func TestRoundHalfUp(t *testing.T) {
	for _, c := range []struct{ n, d, want int64 }{{5, 2, 3}, {3, 2, 2}, {7, 3, 2}, {1, 3, 0}, {1, 2, 1}, {0, 1, 0}} {
		if got := roundHalfUp(new(big.Rat).SetFrac64(c.n, c.d)); got != c.want {
			t.Errorf("%d/%d = %d, want %d", c.n, c.d, got, c.want)
		}
	}
}

func irr(a int64) money.Money { return money.Money{Amount: a, Currency: "IRR"} }

func TestComputeErrors(t *testing.T) {
	face := money.Money{Amount: 10000, Currency: "AFN"}
	if _, err := Compute(money.Money{Amount: 1, Currency: "USD"}, afnToIRR("1"), nil, 1); !errors.Is(err, ErrRateMismatch) {
		t.Errorf("mismatch: %v", err)
	}
	if _, err := Compute(face, afnToIRR("1"), nil, 0); !errors.Is(err, ErrInvalidRoundingCfg) {
		t.Errorf("rounding: %v", err)
	}
	if _, err := Compute(face, afnToIRR("1"), &Rule{FixedFee: &money.Money{Amount: 1, Currency: "USD"}}, 1); !errors.Is(err, ErrFeeCurrency) {
		t.Errorf("fee currency: %v", err)
	}
	if _, err := Compute(face, afnToIRR("1"), &Rule{DiscountBPS: 10000}, 1); !errors.Is(err, ErrNonPositiveTotal) {
		t.Errorf("free product: %v", err)
	}
	if _, err := Compute(face, afnToIRR("abc"), nil, 1); err == nil {
		t.Error("bad rate accepted")
	}
}

func TestParseRate(t *testing.T) {
	for _, ok := range []string{"1", "14000", "0.00000001", "123456789012.12345678"} {
		if _, err := ParseRate(ok); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "0", "0.0", "-1", "1e3", "1.123456789", "1,5", "1234567890123"} {
		if _, err := ParseRate(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	r, _ := ParseRate("14000.5")
	if FormatRate(r) != "14000.50000000" {
		t.Error(FormatRate(r))
	}
}

func TestFxRateValidate(t *testing.T) {
	ok := afnToIRR("14000.5")
	if err := ok.Validate(); err != nil || ok.Rate != "14000.50000000" {
		t.Fatalf("%v %s", err, ok.Rate)
	}
	cases := map[string]func(*FxRate){
		"base":        func(r *FxRate) { r.Base = "EUR" },
		"quote":       func(r *FxRate) { r.Quote = "AFN" },
		"rate":        func(r *FxRate) { r.Rate = "0" },
		"source":      func(r *FxRate) { r.Source = "" },
		"valid_until": func(r *FxRate) { r.ValidUntil = r.ValidFrom },
	}
	for field, mutate := range cases {
		r := afnToIRR("1")
		mutate(&r)
		var fe FieldErrors
		if err := r.Validate(); !errors.As(err, &fe) || fe[field] == "" || fe.Error() == "" {
			t.Errorf("%s: %v", field, err)
		}
	}
}

func TestRuleValidate(t *testing.T) {
	good := []Rule{
		{Scope: ScopeGlobal, ValidFrom: t0},
		{Scope: ScopeCountry, ScopeRef: ptr("AF"), ValidFrom: t0, ValidUntil: ptr(t0.Add(time.Hour))},
		{Scope: ScopeOperator, ScopeRef: ptr("ROSHAN"), ValidFrom: t0, FixedFee: &money.Money{Amount: 5, Currency: "IRR"}},
		{Scope: ScopeProduct, ScopeRef: ptr(uuid.NewString()), ValidFrom: t0},
	}
	for _, r := range good {
		if err := r.Validate(); err != nil {
			t.Errorf("%+v: %v", r, err)
		}
	}
	bad := map[string]Rule{
		"scope":        {Scope: "planet", ValidFrom: t0},
		"scope_ref":    {Scope: ScopeGlobal, ScopeRef: ptr("x"), ValidFrom: t0},
		"margin_bps":   {Scope: ScopeGlobal, MarginBPS: 10001, ValidFrom: t0},
		"discount_bps": {Scope: ScopeGlobal, DiscountBPS: -1, ValidFrom: t0},
		"fixed_fee":    {Scope: ScopeGlobal, FixedFee: &money.Money{Amount: -1, Currency: "IRR"}, ValidFrom: t0},
		"priority":     {Scope: ScopeGlobal, Priority: 1001, ValidFrom: t0},
		"valid_from":   {Scope: ScopeGlobal},
		"valid_until":  {Scope: ScopeGlobal, ValidFrom: t0, ValidUntil: ptr(t0)},
	}
	bad["scope_ref "] = Rule{Scope: ScopeOperator, ValidFrom: t0}
	bad["scope_ref  "] = Rule{Scope: ScopeCountry, ScopeRef: ptr("afg"), ValidFrom: t0}
	bad["scope_ref   "] = Rule{Scope: ScopeProduct, ScopeRef: ptr("nope"), ValidFrom: t0}
	for name, r := range bad {
		field := name
		for len(field) > 0 && field[len(field)-1] == ' ' {
			field = field[:len(field)-1]
		}
		var fe FieldErrors
		if err := r.Validate(); !errors.As(err, &fe) || fe[field] == "" {
			t.Errorf("%q: %v", name, err)
		}
	}
}

func TestSelectRule(t *testing.T) {
	pid := uuid.New()
	target := Target{ProductID: pid, OperatorCode: "ROSHAN", Country: "AF"}
	rule := func(id int, scope string, ref *string, prio int, mods ...func(*Rule)) Rule {
		r := Rule{ID: uuid.NewSHA1(uuid.Nil, []byte{byte(id)}), Scope: scope, ScopeRef: ref, Priority: prio,
			Active: true, ValidFrom: t0.Add(-time.Hour), CreatedAt: t0.Add(time.Duration(id) * time.Second)}
		for _, m := range mods {
			m(&r)
		}
		return r
	}
	global := rule(1, ScopeGlobal, nil, 100)
	country := rule(2, ScopeCountry, ptr("AF"), 100)
	operator := rule(3, ScopeOperator, ptr("ROSHAN"), 100)
	otherOp := rule(4, ScopeOperator, ptr("AWCC"), 0)
	product := rule(5, ScopeProduct, ptr(pid.String()), 100)
	inactive := rule(6, ScopeProduct, ptr(pid.String()), 0, func(r *Rule) { r.Active = false })
	expired := rule(7, ScopeProduct, ptr(pid.String()), 0, func(r *Rule) { r.ValidUntil = ptr(t0) })
	future := rule(8, ScopeProduct, ptr(pid.String()), 0, func(r *Rule) { r.ValidFrom = t0.Add(time.Minute) })
	opPrio := rule(9, ScopeOperator, ptr("ROSHAN"), 10)
	opNewer := rule(10, ScopeOperator, ptr("ROSHAN"), 10)

	cases := []struct {
		name  string
		rules []Rule
		want  *Rule
	}{
		{"none", nil, nil},
		{"global only", []Rule{global}, &global},
		{"country beats global", []Rule{global, country}, &country},
		{"operator beats country", []Rule{country, operator, otherOp}, &operator},
		{"product beats all", []Rule{global, country, operator, product}, &product},
		{"inactive, expired and future ignored", []Rule{operator, inactive, expired, future}, &operator},
		{"lower priority wins in a scope", []Rule{operator, opPrio}, &opPrio},
		{"newest wins on a tie", []Rule{opPrio, opNewer}, &opNewer},
	}
	for _, c := range cases {
		got := SelectRule(c.rules, target, t0)
		if (got == nil) != (c.want == nil) || (got != nil && got.ID != c.want.ID) {
			t.Errorf("%s: got %+v want %+v", c.name, got, c.want)
		}
	}
}

func TestConsume(t *testing.T) {
	user, order, other := uuid.New(), uuid.New(), uuid.New()
	newQ := func() Quote { return Quote{UserID: user, ExpiresAt: t0.Add(QuoteTTL)} }

	q := newQ()
	if err := q.Consume(order, user, t0); err != nil || *q.ConsumedByOrderID != order || !q.ConsumedAt.Equal(t0) {
		t.Fatalf("consume: %v %+v", err, q)
	}
	// Same order again, even after expiry: replay.
	if err := q.Consume(order, user, t0.Add(time.Hour)); !IsReplay(err) {
		t.Fatalf("replay: %v", err)
	}
	if err := q.Consume(other, user, t0); !errors.Is(err, ErrQuoteConsumed) {
		t.Fatalf("other order: %v", err)
	}
	q = newQ()
	if err := q.Consume(order, user, t0.Add(QuoteTTL)); !errors.Is(err, ErrQuoteExpired) {
		t.Fatalf("expired: %v", err)
	}
	if err := q.Consume(order, other, t0); !errors.Is(err, ErrQuoteUserMismatch) {
		t.Fatalf("user mismatch: %v", err)
	}
}
