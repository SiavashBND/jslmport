package config

import "testing"

func TestAutoRefundCeiling(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://x")
	t.Setenv("RABBITMQ_URL", "amqp://x")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	// Business decision (stage 7): automatic up to 100,000 toman; Iran keeps its old variables.
	if c.PayCurrency != "IRR" || c.AutoRefundMax != 1_000_000 || c.UserDailyAmount != 50_000_000 {
		t.Fatalf("Iran defaults: %s, ceiling %d, daily %d", c.PayCurrency, c.AutoRefundMax, c.UserDailyAmount)
	}
	// Compose passes an unset variable as "": that must mean "not set", not "invalid".
	t.Setenv("AUTO_REFUND_MAX", "")
	t.Setenv("RISK_USER_DAILY_AMOUNT", "")
	if c, err := Load(); err != nil || c.AutoRefundMax != 1_000_000 {
		t.Fatalf("empty generic variables: %d %v", c.AutoRefundMax, err)
	}
	t.Setenv("AUTO_REFUND_MAX_TOMAN", "0")
	if c, _ := Load(); c.AutoRefundMax != 0 {
		t.Fatal("0 must mean every refund needs a person")
	}
	t.Setenv("AUTO_REFUND_MAX_TOMAN", "-1")
	if _, err := Load(); err == nil {
		t.Fatal("negative ceiling accepted")
	}
}

func TestOtherCurrencyNeedsExplicitLimits(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://x")
	t.Setenv("RABBITMQ_URL", "amqp://x")
	t.Setenv("PAY_CURRENCY", "EUR")
	// Toman variables must never be read as euro cents.
	t.Setenv("AUTO_REFUND_MAX_TOMAN", "100000")
	if _, err := Load(); err == nil {
		t.Fatal("EUR without AUTO_REFUND_MAX / RISK_USER_DAILY_AMOUNT accepted")
	}
	t.Setenv("AUTO_REFUND_MAX", "2000")
	t.Setenv("RISK_USER_DAILY_AMOUNT", "50000")
	c, err := Load()
	if err != nil || c.AutoRefundMax != 2000 || c.UserDailyAmount != 50000 {
		t.Fatalf("EUR limits: %+v %v", c, err)
	}
	t.Setenv("AUTO_REFUND_MAX", "20 euro")
	if _, err := Load(); err == nil {
		t.Fatal("unparsable amount accepted")
	}
	t.Setenv("AUTO_REFUND_MAX", "2000")
	t.Setenv("PAY_CURRENCY", "XXX")
	if _, err := Load(); err == nil {
		t.Fatal("unknown PAY_CURRENCY accepted")
	}
}
