package config

import "testing"

func TestPayCurrencies(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://x")
	if c, err := Load(); err != nil || len(c.PayCurrencies) != 1 || c.PayCurrencies[0] != "IRR" {
		t.Fatalf("Iran default: %v %v", c.PayCurrencies, err)
	}
	t.Setenv("PAY_CURRENCIES", "EUR")
	if c, err := Load(); err != nil || c.PayCurrencies[0] != "EUR" {
		t.Fatalf("EUR: %v %v", c.PayCurrencies, err)
	}
	t.Setenv("PAY_CURRENCIES", "EUR,toman")
	if _, err := Load(); err == nil {
		t.Fatal("unknown pay currency accepted")
	}
}
