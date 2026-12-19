package config

import (
	"net/netip"
	"testing"
)

func TestParseAllowlist(t *testing.T) {
	got, err := ParseAllowlist(" acme=185.231.112.0/22, 5.6.7.8 ;")
	if err != nil {
		t.Fatal(err)
	}
	if len(got["acme"]) != 2 || got["acme"][1] != netip.MustParsePrefix("5.6.7.8/32") {
		t.Fatalf("got %v", got)
	}
	for _, bad := range []string{"noname", "=1.2.3.4", "p=1.2.3"} {
		if _, err := ParseAllowlist(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestMockRefusedInProd(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://x")
	t.Setenv("RABBITMQ_URL", "amqp://x")
	t.Setenv("ENVIRONMENT", "prod")
	c, err := Load()
	if err != nil || c.MockProviderEnabled {
		t.Fatalf("prod default: mock=%v err=%v", c.MockProviderEnabled, err)
	}
	t.Setenv("MOCK_PROVIDER_ENABLED", "true")
	if _, err := Load(); err == nil {
		t.Fatal("mock supplier accepted in prod")
	}
}

func TestEscalateUnknownAfter(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://x")
	t.Setenv("RABBITMQ_URL", "amqp://x")
	c, err := Load()
	if err != nil || c.EscalateAfter.Hours() != 12 {
		t.Fatalf("default: %v err=%v (business decision: 12 hours)", c.EscalateAfter, err)
	}
	for _, bad := range []string{"10s", "200h"} {
		t.Setenv("ESCALATE_UNKNOWN_AFTER", bad)
		if _, err := Load(); err == nil {
			t.Errorf("ESCALATE_UNKNOWN_AFTER=%s accepted", bad)
		}
	}
}
