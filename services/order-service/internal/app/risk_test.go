package app

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/siavashbnd/jslmport/shared/go/apperr"
	"github.com/siavashbnd/jslmport/shared/go/money"
)

func TestJudge(t *testing.T) {
	l := DefaultRiskLimits()
	irr := func(n int64) money.Money { return money.Money{Amount: n, Currency: "IRR"} }
	for _, tc := range []struct {
		name string
		st   RiskStats
		amt  money.Money
		rule string
		code string
		max  int64 // details.max shown to the buyer (0: not a daily cap)
	}{
		{"clean", RiskStats{}, irr(1_000_000), "", "", 0},
		{"just under every cap", RiskStats{UserOrders: 9, UserAmount: 48_000_000, UserBurst: 2, RecipientOrders: 4, RecipientUsers: 2}, irr(2_000_000), "", "", 0},
		{"burst", RiskStats{UserBurst: 3}, irr(1), "user_burst", CodeOrderRateLimited, 0},
		{"many accounts one number", RiskStats{RecipientUsers: 3}, irr(1), "recipient_many_accounts", CodeOrderRefused, 0},
		{"user orders", RiskStats{UserOrders: 10}, irr(1), "user_daily_orders", CodeDailyLimit, 10},
		{"user amount", RiskStats{UserAmount: 49_000_000}, irr(1_000_001), "user_daily_amount", CodeDailyLimit, 5_000_000},
		{"recipient orders", RiskStats{RecipientOrders: 5}, irr(1), "recipient_daily_orders", CodeDailyLimit, 5},
	} {
		err := l.Judge(tc.st, tc.amt)
		var re *riskError
		if tc.rule == "" {
			if err != nil {
				t.Errorf("%s: %v", tc.name, err)
			}
			continue
		}
		if !errors.As(err, &re) || re.rule != tc.rule || apperr.From(err).Code != tc.code {
			t.Errorf("%s: %v", tc.name, err)
		}
		if tc.max != 0 && apperr.From(err).Details["max"] != tc.max {
			t.Errorf("%s: details.max = %v, want %d (the cap in force, toman for amounts)", tc.name, apperr.From(err).Details["max"], tc.max)
		}
	}
	// The amount cap is in the configured currency; an order in another currency
	// is refused instead of skipping the cap (the old IRR-only check skipped it).
	if err := l.Judge(RiskStats{}, money.Money{Amount: 1, Currency: "EUR"}); apperr.From(err).Code != CodeOrderRefused {
		t.Errorf("EUR order under IRR limits: %v", err)
	}
	eur := RiskLimits{Currency: "EUR", UserDailyAmount: 50_000} // 500 euro
	if err := eur.Judge(RiskStats{UserAmount: 49_900}, money.Money{Amount: 100, Currency: "EUR"}); err != nil {
		t.Errorf("EUR exactly at the cap: %v", err)
	}
	err := eur.Judge(RiskStats{UserAmount: 49_900}, money.Money{Amount: 101, Currency: "EUR"})
	if apperr.From(err).Code != CodeDailyLimit || apperr.From(err).Details["max"] != int64(500) {
		t.Errorf("EUR one cent over the cap: %v (details %v), want max 500 euro", err, apperr.From(err).Details)
	}
	// Zero limits fall back to the defaults, never to "unlimited".
	if (RiskLimits{}).Judge(RiskStats{UserOrders: 10}, irr(1)) == nil {
		t.Fatal("zero-value limits must not disable the caps")
	}
}

func TestAuditHashChain(t *testing.T) {
	ts := time.Date(2026, 12, 12, 10, 0, 0, 123456000, time.UTC)
	a := AuditEntry{Action: "refund.approved", TargetType: "order", TargetID: "o1", ActorID: "admin-2", Via: "svc:admin",
		Reason: "ok", Before: json.RawMessage(`{"b":1,"a":2}`), CreatedAt: ts}
	a.Seal(1, GenesisHash)
	if a.Hash == "" || a.ComputeHash() != a.Hash {
		t.Fatal("seal")
	}
	// jsonb may reorder keys: the hash does not change.
	b := a
	b.Before = json.RawMessage(`{"a": 2, "b": 1}`)
	if b.ComputeHash() != a.Hash {
		t.Fatal("key order changed the hash")
	}
	for name, mut := range map[string]func(e *AuditEntry){
		"actor":  func(e *AuditEntry) { e.ActorID = "admin-3" },
		"reason": func(e *AuditEntry) { e.Reason = "ok!" },
		"before": func(e *AuditEntry) { e.Before = json.RawMessage(`{"a":3,"b":1}`) },
		"time":   func(e *AuditEntry) { e.CreatedAt = e.CreatedAt.Add(time.Microsecond) },
		"prev":   func(e *AuditEntry) { e.PrevHash = "x" },
		"id":     func(e *AuditEntry) { e.ID = 2 },
	} {
		c := a
		mut(&c)
		if c.ComputeHash() == a.Hash {
			t.Errorf("changing %s kept the hash", name)
		}
	}
}
