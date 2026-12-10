package config

import (
	"net/netip"
	"testing"
)

func TestParseAllowlist(t *testing.T) {
	got, err := ParseAllowlist(" zarinpal=185.231.112.0/22, 5.6.7.8 ; other=10.1.2.3/8 ;")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{"zarinpal": {"185.231.112.0/22", "5.6.7.8/32"}, "other": {"10.0.0.0/8"}}
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for gw, list := range want {
		for i, p := range list {
			if got[gw][i] != netip.MustParsePrefix(p) {
				t.Errorf("%s[%d] = %s, want %s", gw, i, got[gw][i], p)
			}
		}
	}
	for _, bad := range []string{"nogateway", "=1.2.3.4", "gw=1.2.3", "gw=1.2.3.4/40"} {
		if _, err := ParseAllowlist(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if m, err := ParseAllowlist(""); err != nil || len(m) != 0 {
		t.Errorf("empty: %v %v", m, err)
	}
}

func TestLoadRules(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://x")
	t.Setenv("RABBITMQ_URL", "amqp://x")
	c, err := Load()
	if err != nil || !c.MockGatewayEnabled || c.DefaultGateway != "mock" {
		t.Fatalf("dev defaults: %+v %v", c, err)
	}
	t.Setenv("ENVIRONMENT", "prod")
	if c, err := Load(); err != nil || c.MockGatewayEnabled {
		t.Fatalf("prod disables the mock by default: %v", err)
	}
	t.Setenv("MOCK_GATEWAY_ENABLED", "true")
	if _, err := Load(); err == nil {
		t.Fatal("mock gateway accepted in prod")
	}
	t.Setenv("MOCK_GATEWAY_ENABLED", "false")
	t.Setenv("PAYMENT_TTL", "30m")
	if _, err := Load(); err == nil {
		t.Fatal("PAYMENT_TTL of 30m accepted")
	}
}
