// Package money is the platform's monetary value type. Amounts are integers
// in the smallest unit of the currency — never floats. See ADR-0004.
package money

import (
	"errors"
	"fmt"
)

// Supported ISO 4217 currency codes.
const (
	IRR = "IRR" // Iranian rial — stored in rials (exponent 0); toman is display-only (1 toman = 10 rials)
	AFN = "AFN" // Afghan afghani — stored in puls (exponent 2)
	USD = "USD" // US dollar — stored in cents (exponent 2)
)

var exponents = map[string]int{IRR: 0, AFN: 2, USD: 2}

var (
	ErrUnknownCurrency  = errors.New("money: unknown currency")
	ErrCurrencyMismatch = errors.New("money: currency mismatch")
	ErrOverflow         = errors.New("money: overflow")
)

// Money is an amount in the smallest unit of Currency.
type Money struct {
	Amount   int64  `json:"amount"`
	Currency string `json:"currency"`
}

func New(amount int64, currency string) (Money, error) {
	if _, ok := exponents[currency]; !ok {
		return Money{}, fmt.Errorf("%w: %q", ErrUnknownCurrency, currency)
	}
	return Money{Amount: amount, Currency: currency}, nil
}

// Exponent returns the number of minor-unit digits used for currency.
func Exponent(currency string) (int, error) {
	e, ok := exponents[currency]
	if !ok {
		return 0, fmt.Errorf("%w: %q", ErrUnknownCurrency, currency)
	}
	return e, nil
}

// Validate checks the currency is supported.
func (m Money) Validate() error {
	_, err := Exponent(m.Currency)
	return err
}

func (m Money) Add(o Money) (Money, error) {
	if m.Currency != o.Currency {
		return Money{}, ErrCurrencyMismatch
	}
	s := m.Amount + o.Amount
	if (s > m.Amount) != (o.Amount > 0) {
		return Money{}, ErrOverflow
	}
	return Money{Amount: s, Currency: m.Currency}, nil
}

func (m Money) Sub(o Money) (Money, error) {
	return m.Add(Money{Amount: -o.Amount, Currency: o.Currency})
}

func (m Money) IsZero() bool     { return m.Amount == 0 }
func (m Money) IsNegative() bool { return m.Amount < 0 }

func (m Money) String() string {
	e := exponents[m.Currency]
	if e == 0 {
		return fmt.Sprintf("%d %s", m.Amount, m.Currency)
	}
	p := int64(1)
	for i := 0; i < e; i++ {
		p *= 10
	}
	sign := ""
	a := m.Amount
	if a < 0 {
		sign, a = "-", -a
	}
	return fmt.Sprintf("%s%d.%0*d %s", sign, a/p, e, a%p, m.Currency)
}
