package domain

import (
	"strings"
	"testing"
	"time"
)

func TestFxChangeCheck(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	p := FxPolicy{AFNSource: "dab", ReferenceSource: "bonbast", AlertBPS: 200, MaxInputAge: 24 * time.Hour, MaxValidity: 7 * 24 * time.Hour}
	ok := func() FxChange {
		at := now.Add(-time.Hour)
		return FxChange{
			AFNPerUSD:    FxInput{Rate: "70", Source: "DAB", ObservedAt: at},
			IRRPerUSD:    FxInput{Rate: "1020000", Source: "office", ObservedAt: at},
			IRRReference: FxInput{Rate: "1000000", Source: " bonbast ", ObservedAt: at},
			ValidFrom:    now, ValidUntil: now.Add(48 * time.Hour),
		}
	}
	c := ok()
	res, err := c.Check(p, now)
	// 2.0% exactly is not above the threshold.
	if err != nil || res.Rate != "14571.42857143" || res.DeviationBPS != 200 || res.Flagged || res.AlertBPS != 200 {
		t.Fatalf("%+v %v", res, err)
	}
	c.IRRPerUSD.Rate = "1020001"
	if res, _ := c.Check(p, now); res.DeviationBPS != 201 || !res.Flagged {
		t.Fatalf("just above: %+v", res)
	}
	c.IRRPerUSD.Rate = "980000"
	if res, _ := c.Check(p, now); res.DeviationBPS != 200 || res.Flagged {
		t.Fatalf("below the reference: %+v", res)
	}
	src := c.Source("req-1", res)
	if !strings.Contains(src, "req-1") || !strings.Contains(src, "DAB") || len(src) > 200 {
		t.Fatalf("source %q", src)
	}
	long := ok()
	long.IRRPerUSD.Source = strings.Repeat("x", 100)
	if r, err := long.Check(p, now); err != nil || len(long.Source("0190d2a4-1c5e-7f00-8000-000000000000", r)) > 200 {
		t.Fatal("long sources do not fit")
	}
	for name, mut := range map[string]func(c *FxChange){
		"afn source":      func(c *FxChange) { c.AFNPerUSD.Source = "bonbast" },
		"ref source":      func(c *FxChange) { c.IRRReference.Source = "xe" },
		"same irr source": func(c *FxChange) { c.IRRPerUSD.Source = "Bonbast" },
		"empty source":    func(c *FxChange) { c.IRRPerUSD.Source = " " },
		"bad rate":        func(c *FxChange) { c.AFNPerUSD.Rate = "-1" },
		"stale":           func(c *FxChange) { c.IRRReference.ObservedAt = now.Add(-25 * time.Hour) },
		"future":          func(c *FxChange) { c.AFNPerUSD.ObservedAt = now.Add(time.Hour) },
		"missing time":    func(c *FxChange) { c.IRRPerUSD.ObservedAt = time.Time{} },
		"no window":       func(c *FxChange) { c.ValidUntil = c.ValidFrom },
		"long window":     func(c *FxChange) { c.ValidUntil = now.Add(8 * 24 * time.Hour) },
		"expired":         func(c *FxChange) { c.ValidFrom, c.ValidUntil = now.Add(-3*time.Hour), now.Add(-time.Hour) },
		"out of range":    func(c *FxChange) { c.AFNPerUSD.Rate = "0.00000001"; c.IRRPerUSD.Rate = "999999999999" },
	} {
		c := ok()
		mut(&c)
		if _, err := c.Check(p, now); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}
