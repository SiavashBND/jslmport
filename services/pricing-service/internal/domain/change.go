package domain

import (
	"fmt"
	"math/big"
	"strings"
	"time"
)

// Manual changes to rates and pricing rules take two different admins
// (security directive 8): one requests, another approves. Decision of
// 2026-12: the AFN rate comes from Da Afghanistan Bank (AFN per USD); the
// toman rate (IRR per USD) is compared with a second source (Bonbast); a
// difference above a configurable threshold (default 2%) raises an alert.

const (
	ChangeFxRate      = "fx_rate"
	ChangePricingRule = "pricing_rule"
)

// FxInput is one observed rate: how many units of the quote currency one
// USD buys, where it came from and when it was read.
type FxInput struct {
	Rate       string    `json:"rate"`
	Source     string    `json:"source"`
	ObservedAt time.Time `json:"observed_at"`
}

// FxChange is a manual AFN→IRR rate built from its two legs, plus the
// second-source reference for the IRR leg.
type FxChange struct {
	AFNPerUSD    FxInput   `json:"afn_per_usd"`
	IRRPerUSD    FxInput   `json:"irr_per_usd"`
	IRRReference FxInput   `json:"irr_per_usd_reference"`
	ValidFrom    time.Time `json:"valid_from"`
	ValidUntil   time.Time `json:"valid_until"`
}

// FxPolicy: who may be a source and how far the two IRR sources may differ.
type FxPolicy struct {
	AFNSource       string        // e.g. "dab" (Da Afghanistan Bank)
	ReferenceSource string        // e.g. "bonbast"
	AlertBPS        int           // reference difference that raises an alert (200 = 2%)
	MaxInputAge     time.Duration // inputs older than this are refused
	MaxValidity     time.Duration // longest validity window of a manual rate
}

// FxResult is what the inputs mean: the AFN→IRR rate and how far the IRR
// leg is from the reference.
type FxResult struct {
	Rate         string `json:"rate"`          // IRR per AFN, 8 fraction digits
	DeviationBPS int64  `json:"deviation_bps"` // |irr - reference| / reference, basis points, rounded up
	Flagged      bool   `json:"flagged"`       // deviation above the alert threshold
	AlertBPS     int    `json:"alert_bps"`
}

func sameSource(a, b string) bool {
	return strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b))
}

// Check validates the inputs at `now` and computes the rate. It is run when
// the change is requested and again when it is approved (inputs must still
// be fresh then).
func (c *FxChange) Check(p FxPolicy, now time.Time) (FxResult, error) {
	errs := FieldErrors{}
	legs := map[string]*FxInput{"afn_per_usd": &c.AFNPerUSD, "irr_per_usd": &c.IRRPerUSD, "irr_per_usd_reference": &c.IRRReference}
	rats := map[string]*big.Rat{}
	for name, in := range legs {
		in.Source = strings.TrimSpace(in.Source)
		r, err := ParseRate(in.Rate)
		switch {
		case err != nil:
			errs[name+".rate"] = err.Error()
		default:
			rats[name] = r
		}
		if in.Source == "" || len(in.Source) > 100 {
			errs[name+".source"] = "required, at most 100 characters"
		}
		switch {
		case in.ObservedAt.IsZero():
			errs[name+".observed_at"] = "required"
		case in.ObservedAt.After(now.Add(5 * time.Minute)):
			errs[name+".observed_at"] = "in the future"
		case now.Sub(in.ObservedAt) > p.MaxInputAge:
			errs[name+".observed_at"] = fmt.Sprintf("older than %s: read the rate again", p.MaxInputAge)
		}
	}
	if !sameSource(c.AFNPerUSD.Source, p.AFNSource) {
		errs["afn_per_usd.source"] = "must be " + p.AFNSource
	}
	if !sameSource(c.IRRReference.Source, p.ReferenceSource) {
		errs["irr_per_usd_reference.source"] = "must be " + p.ReferenceSource
	}
	if c.IRRPerUSD.Source != "" && sameSource(c.IRRPerUSD.Source, c.IRRReference.Source) {
		errs["irr_per_usd.source"] = "must differ from the reference source"
	}
	switch {
	case c.ValidFrom.IsZero() || c.ValidUntil.IsZero() || !c.ValidUntil.After(c.ValidFrom):
		errs["valid_until"] = "valid_from and valid_until are required, valid_until after valid_from"
	case c.ValidUntil.Sub(c.ValidFrom) > p.MaxValidity:
		errs["valid_until"] = fmt.Sprintf("a manual rate is valid at most %s", p.MaxValidity)
	case !c.ValidUntil.After(now):
		errs["valid_until"] = "already expired"
	}
	if len(errs) > 0 {
		return FxResult{}, errs
	}
	rate := new(big.Rat).Quo(rats["irr_per_usd"], rats["afn_per_usd"])
	ref := rats["irr_per_usd_reference"]
	diff := new(big.Rat).Sub(rats["irr_per_usd"], ref)
	diff.Abs(diff)
	bps := new(big.Rat).Quo(new(big.Rat).Mul(diff, big.NewRat(10000, 1)), ref)
	dev := ceilRat(bps)
	formatted, err := roundRate(rate)
	if err != nil {
		return FxResult{}, FieldErrors{"irr_per_usd.rate": err.Error()}
	}
	return FxResult{Rate: formatted, DeviationBPS: dev, Flagged: dev > int64(p.AlertBPS), AlertBPS: p.AlertBPS}, nil
}

// ceilRat rounds a non-negative rational up to an integer.
func ceilRat(r *big.Rat) int64 {
	q, m := new(big.Int).QuoRem(r.Num(), r.Denom(), new(big.Int))
	if m.Sign() > 0 {
		q.Add(q, big.NewInt(1))
	}
	return q.Int64()
}

// roundRate rounds to 8 fraction digits (half up) and checks it fits
// numeric(20,8) and is positive.
func roundRate(r *big.Rat) (string, error) {
	s := r.FloatString(8)
	if _, err := ParseRate(s); err != nil {
		return "", fmt.Errorf("the resulting AFN rate %s is out of range", s)
	}
	return s, nil
}

// Source describes where a manual rate came from; it is stored with the
// rate (at most 200 characters). The full inputs stay on the change request.
func (c FxChange) Source(requestID string, res FxResult) string {
	return fmt.Sprintf("manual %s: %s AFN/USD, %s IRR/USD (ref %s, %d bps)", requestID,
		clip(c.AFNPerUSD.Source), clip(c.IRRPerUSD.Source), clip(c.IRRReference.Source), res.DeviationBPS)
}

func clip(s string) string {
	if r := []rune(s); len(r) > 30 {
		return string(r[:30])
	}
	return s
}
