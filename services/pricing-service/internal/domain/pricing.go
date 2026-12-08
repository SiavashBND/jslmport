// Package domain holds pricing rules: FX rates, pricing rules and the quote
// computation. Money is integer minor units (ADR-0004); intermediate maths
// uses exact rationals, never floats. No HTTP or DB code here.
package domain

import (
	"errors"
	"math/big"
	"regexp"
	"time"

	"github.com/google/uuid"

	"github.com/siavashbnd/jslmport/shared/go/money"
)

// FieldErrors maps a field name to its problem.
type FieldErrors map[string]string

func (f FieldErrors) Error() string { return "invalid fields" }

func (f FieldErrors) orNil() error {
	if len(f) == 0 {
		return nil
	}
	return f
}

// ---- FX rates -------------------------------------------------------------------

// FxRate: 1 unit of Base costs Rate units of Quote (major units, e.g.
// 1 AFN = 14000 IRR).
type FxRate struct {
	ID         uuid.UUID
	Base       string
	Quote      string
	Rate       string // decimal text, at most 8 fraction digits
	Source     string
	RecordedAt time.Time
	ValidFrom  time.Time
	ValidUntil time.Time
	CreatedBy  string
}

var rateRe = regexp.MustCompile(`^[0-9]{1,12}(\.[0-9]{1,8})?$`)

// ParseRate parses a positive decimal rate exactly.
func ParseRate(s string) (*big.Rat, error) {
	if !rateRe.MatchString(s) {
		return nil, errors.New("rate must be a positive decimal with at most 8 fraction digits")
	}
	r, ok := new(big.Rat).SetString(s)
	if !ok || r.Sign() <= 0 {
		return nil, errors.New("rate must be positive")
	}
	return r, nil
}

// FormatRate renders a rate with exactly 8 fraction digits (numeric(20,8)).
func FormatRate(r *big.Rat) string { return r.FloatString(8) }

// Validate checks a rate before it is recorded: no rate without a source
// and a validity window (CLAUDE.md §2.3).
func (r *FxRate) Validate() error {
	errs := FieldErrors{}
	for field, c := range map[string]string{"base": r.Base, "quote": r.Quote} {
		if _, err := money.Exponent(c); err != nil {
			errs[field] = "must be IRR, AFN or USD"
		}
	}
	if r.Base == r.Quote {
		errs["quote"] = "must differ from base"
	}
	if rat, err := ParseRate(r.Rate); err != nil {
		errs["rate"] = err.Error()
	} else {
		r.Rate = FormatRate(rat)
	}
	if r.Source == "" || len(r.Source) > 200 {
		errs["source"] = "required, at most 200 characters"
	}
	if r.ValidFrom.IsZero() || r.ValidUntil.IsZero() || !r.ValidUntil.After(r.ValidFrom) {
		errs["valid_until"] = "valid_from and valid_until are required, valid_until after valid_from"
	}
	return errs.orNil()
}

// ---- pricing rules --------------------------------------------------------------

// Rule scopes, from least to most specific.
const (
	ScopeGlobal   = "global"
	ScopeCountry  = "country"
	ScopeOperator = "operator"
	ScopeProduct  = "product"
)

var specificity = map[string]int{ScopeGlobal: 0, ScopeCountry: 1, ScopeOperator: 2, ScopeProduct: 3}

type Rule struct {
	ID          uuid.UUID
	Scope       string
	ScopeRef    *string
	MarginBPS   int
	DiscountBPS int
	FixedFee    *money.Money
	Priority    int
	Active      bool
	ValidFrom   time.Time
	ValidUntil  *time.Time
	CreatedBy   string
	CreatedAt   time.Time
}

var countryRe = regexp.MustCompile(`^[A-Z]{2}$`)

func (r *Rule) Validate() error {
	errs := FieldErrors{}
	if _, ok := specificity[r.Scope]; !ok {
		errs["scope"] = "must be global, country, operator or product"
	}
	switch {
	case r.Scope == ScopeGlobal && r.ScopeRef != nil:
		errs["scope_ref"] = "must be null for global rules"
	case r.Scope != ScopeGlobal && (r.ScopeRef == nil || *r.ScopeRef == ""):
		errs["scope_ref"] = "required for " + r.Scope + " rules"
	case r.Scope == ScopeCountry && !countryRe.MatchString(*r.ScopeRef):
		errs["scope_ref"] = "ISO country code, e.g. AF"
	case r.Scope == ScopeProduct && uuid.Validate(*r.ScopeRef) != nil:
		errs["scope_ref"] = "product id (uuid)"
	}
	if r.MarginBPS < 0 || r.MarginBPS > 10000 {
		errs["margin_bps"] = "must be 0..10000"
	}
	if r.DiscountBPS < 0 || r.DiscountBPS > 10000 {
		errs["discount_bps"] = "must be 0..10000"
	}
	if r.FixedFee != nil {
		if r.FixedFee.Validate() != nil || r.FixedFee.Amount < 0 {
			errs["fixed_fee"] = "non-negative amount in IRR, AFN or USD"
		}
	}
	if r.Priority < 0 || r.Priority > 1000 {
		errs["priority"] = "must be 0..1000"
	}
	if r.ValidFrom.IsZero() {
		errs["valid_from"] = "required"
	}
	if r.ValidUntil != nil && !r.ValidUntil.After(r.ValidFrom) {
		errs["valid_until"] = "must be after valid_from"
	}
	return errs.orNil()
}

// Target is what a quote prices; rules match it by scope.
type Target struct {
	ProductID    uuid.UUID
	OperatorCode string
	Country      string
}

func (r Rule) matches(t Target, now time.Time) bool {
	if !r.Active || now.Before(r.ValidFrom) || (r.ValidUntil != nil && !now.Before(*r.ValidUntil)) {
		return false
	}
	switch r.Scope {
	case ScopeGlobal:
		return true
	case ScopeCountry:
		return *r.ScopeRef == t.Country
	case ScopeOperator:
		return *r.ScopeRef == t.OperatorCode
	case ScopeProduct:
		return *r.ScopeRef == t.ProductID.String()
	}
	return false
}

// SelectRule returns the one rule that applies: most specific scope, then
// lowest priority value, then newest. Nil when none applies.
func SelectRule(rules []Rule, t Target, now time.Time) *Rule {
	var best *Rule
	for i := range rules {
		r := &rules[i]
		if !r.matches(t, now) {
			continue
		}
		if best == nil || better(r, best) {
			best = r
		}
	}
	return best
}

func better(a, b *Rule) bool {
	if sa, sb := specificity[a.Scope], specificity[b.Scope]; sa != sb {
		return sa > sb
	}
	if a.Priority != b.Priority {
		return a.Priority < b.Priority
	}
	return a.CreatedAt.After(b.CreatedAt)
}

// CurrencyCountry maps a product's face currency to the recipient country
// (country-scoped rules). The MVP sells Afghan products only.
var CurrencyCountry = map[string]string{"AFN": "AF", "IRR": "IR"}

// ---- quote computation ----------------------------------------------------------

// Breakdown: BasePrice + Margin + Fee - Discount + Rounding = Total, all in
// the pay currency.
type Breakdown struct {
	BasePrice money.Money `json:"base_price"`
	FxRate    string      `json:"fx_rate"`
	FxSource  string      `json:"fx_source"`
	Margin    money.Money `json:"margin"`
	Fee       money.Money `json:"fee"`
	Discount  money.Money `json:"discount"`
	Rounding  money.Money `json:"rounding"`
	Total     money.Money `json:"total"`
}

var (
	ErrRateMismatch       = errors.New("fx rate does not convert the face currency to the pay currency")
	ErrFeeCurrency        = errors.New("rule fee currency is neither the pay nor the face currency")
	ErrNonPositiveTotal   = errors.New("computed total is not positive")
	ErrInvalidRoundingCfg = errors.New("rounding step must be positive")
)

// Compute prices face (in the product's currency) in rate.Quote. roundUpTo
// is the step the final total is rounded up to, in minor units of the pay
// currency (e.g. 1000 rials); 1 means no extra rounding.
func Compute(face money.Money, rate FxRate, rule *Rule, roundUpTo int64) (Breakdown, error) {
	if rate.Base != face.Currency {
		return Breakdown{}, ErrRateMismatch
	}
	if roundUpTo <= 0 {
		return Breakdown{}, ErrInvalidRoundingCfg
	}
	r, err := ParseRate(rate.Rate)
	if err != nil {
		return Breakdown{}, err
	}
	pay := rate.Quote
	// minor(face) / 10^ef * rate * 10^ep  → minor units of pay currency.
	convert := func(m money.Money) (*big.Rat, error) {
		ef, err := money.Exponent(m.Currency)
		if err != nil {
			return nil, err
		}
		ep, _ := money.Exponent(pay)
		v := new(big.Rat).SetInt64(m.Amount)
		v.Mul(v, r)
		return v.Mul(v, pow10Rat(ep-ef)), nil
	}

	baseExact, err := convert(face)
	if err != nil {
		return Breakdown{}, err
	}
	base := roundHalfUp(baseExact)
	var margin, discount, fee int64
	if rule != nil {
		margin = roundHalfUp(bps(baseExact, rule.MarginBPS))
		discount = roundHalfUp(bps(baseExact, rule.DiscountBPS))
		if f := rule.FixedFee; f != nil && f.Amount > 0 {
			switch f.Currency {
			case pay:
				fee = f.Amount
			case face.Currency:
				fx, err := convert(*f)
				if err != nil {
					return Breakdown{}, err
				}
				fee = roundHalfUp(fx)
			default:
				return Breakdown{}, ErrFeeCurrency
			}
		}
	}
	subtotal := base + margin + fee - discount
	if subtotal <= 0 {
		return Breakdown{}, ErrNonPositiveTotal
	}
	total := ((subtotal + roundUpTo - 1) / roundUpTo) * roundUpTo
	m := func(a int64) money.Money { return money.Money{Amount: a, Currency: pay} }
	return Breakdown{
		BasePrice: m(base), FxRate: FormatRate(r), FxSource: rate.Source,
		Margin: m(margin), Fee: m(fee), Discount: m(discount),
		Rounding: m(total - subtotal), Total: m(total),
	}, nil
}

func pow10Rat(n int) *big.Rat {
	p := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(abs(n))), nil)
	if n >= 0 {
		return new(big.Rat).SetInt(p)
	}
	return new(big.Rat).SetFrac(big.NewInt(1), p)
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

func bps(v *big.Rat, b int) *big.Rat {
	return new(big.Rat).Mul(v, big.NewRat(int64(b), 10000))
}

// roundHalfUp rounds a non-negative rational to the nearest integer, halves up.
func roundHalfUp(v *big.Rat) int64 {
	num := new(big.Int).Mul(v.Num(), big.NewInt(2))
	num.Add(num, v.Denom())
	den := new(big.Int).Mul(v.Denom(), big.NewInt(2))
	return new(big.Int).Quo(num, den).Int64()
}

// ---- quotes ---------------------------------------------------------------------

// ProductSnapshot is the product as priced (CLAUDE.md rule 5).
type ProductSnapshot struct {
	Code         string `json:"code"`
	Type         string `json:"type"`
	OperatorCode string `json:"operator_code"`
	NameFA       string `json:"name_fa"`
	NamePRS      string `json:"name_prs"`
	NamePS       string `json:"name_ps"`
	NameEN       string `json:"name_en"`
	DataMB       *int   `json:"data_mb"`
	ValidityDays *int   `json:"validity_days"`
}

type Quote struct {
	ID                uuid.UUID
	UserID            uuid.UUID
	ProductID         uuid.UUID
	Product           ProductSnapshot
	FaceValue         money.Money
	PayAmount         money.Money
	FxRateID          uuid.UUID
	FxRate            string
	RuleID            *uuid.UUID
	Breakdown         Breakdown
	ExpiresAt         time.Time
	ConsumedAt        *time.Time
	ConsumedByOrderID *uuid.UUID
	CreatedAt         time.Time
}

// QuoteTTL is how long a quote can be consumed (CLAUDE.md §2.3).
const QuoteTTL = 10 * time.Minute

// Consume outcomes.
var (
	ErrQuoteExpired          = errors.New("quote expired")
	ErrQuoteConsumed         = errors.New("quote already consumed by another order")
	ErrQuoteUserMismatch     = errors.New("quote belongs to another user")
	errAlreadyConsumedBySame = errors.New("already consumed by this order")
)

// Consume marks the quote used by orderID. Repeating with the same order is
// a no-op that succeeds even after expiry (idempotent retries).
func (q *Quote) Consume(orderID, userID uuid.UUID, now time.Time) error {
	if q.UserID != userID {
		return ErrQuoteUserMismatch
	}
	if q.ConsumedByOrderID != nil {
		if *q.ConsumedByOrderID == orderID {
			return errAlreadyConsumedBySame
		}
		return ErrQuoteConsumed
	}
	if !now.Before(q.ExpiresAt) {
		return ErrQuoteExpired
	}
	q.ConsumedAt, q.ConsumedByOrderID = &now, &orderID
	return nil
}

// IsReplay reports whether a Consume error only means "already done".
func IsReplay(err error) bool { return errors.Is(err, errAlreadyConsumedBySame) }
