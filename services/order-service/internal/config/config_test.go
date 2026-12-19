package config

import "testing"

func TestAutoRefundCeiling(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://x")
	t.Setenv("RABBITMQ_URL", "amqp://x")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	// Business decision (stage 7): automatic up to 100,000 toman.
	if c.AutoRefundMaxToman != 100_000 || c.AutoRefundMaxIRR() != 1_000_000 {
		t.Fatalf("default ceiling %d toman / %d IRR", c.AutoRefundMaxToman, c.AutoRefundMaxIRR())
	}
	t.Setenv("AUTO_REFUND_MAX_TOMAN", "0")
	if c, _ := Load(); c.AutoRefundMaxIRR() != 0 {
		t.Fatal("0 must mean every refund needs a person")
	}
	t.Setenv("AUTO_REFUND_MAX_TOMAN", "-1")
	if _, err := Load(); err == nil {
		t.Fatal("negative ceiling accepted")
	}
}
