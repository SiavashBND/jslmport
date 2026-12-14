// Package config loads payment-service configuration from the environment.
package config

import (
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"time"

	"github.com/siavashbnd/jslmport/shared/go/env"
)

type Config struct {
	ServiceName  string
	Version      string
	Environment  string
	HTTPAddr     string
	LogLevel     string
	OTLPEndpoint string
	SampleRatio  float64

	DatabaseURL    string
	MigrateOnStart bool
	RabbitURL      string

	DefaultGateway string
	// CallbackBaseURL is the public URL gateways call back to (per gateway
	// code appended), e.g. https://api.example.com/api/v1/payments/callbacks
	CallbackBaseURL string
	// CallbackAllowlist: "gw=cidr,cidr;gw2=cidr" (empty: no IP restriction).
	CallbackAllowlist map[string][]netip.Prefix

	MockGatewayEnabled bool
	MockGatewayPageURL string
	MockGatewaySecret  string

	TTL            time.Duration
	VerifyAfter    time.Duration
	VerifyInterval time.Duration
	// RefundInterval: how often queued refunds are sent to the bank.
	RefundInterval time.Duration
	// ReconcileHourUTC: nightly bank reconciliation of the previous UTC day.
	ReconcileHourUTC int

	JWKSURL     string
	JWTIssuer   string
	JWTAudience string
}

func Load() (Config, error) {
	c := Config{
		ServiceName:  "payment-service",
		Version:      env.String("SERVICE_VERSION", "dev"),
		Environment:  env.String("ENVIRONMENT", "dev"),
		HTTPAddr:     env.String("HTTP_ADDR", ":8105"),
		LogLevel:     env.String("LOG_LEVEL", "info"),
		OTLPEndpoint: env.String("OTEL_EXPORTER_OTLP_ENDPOINT", ""),
		SampleRatio:  env.Float("OTEL_TRACES_SAMPLER_RATIO", 1.0),

		DatabaseURL:    env.String("DATABASE_URL", ""),
		MigrateOnStart: env.Bool("MIGRATE_ON_START", false),
		RabbitURL:      env.String("RABBITMQ_URL", ""),

		DefaultGateway:  env.String("DEFAULT_GATEWAY", "mock"),
		CallbackBaseURL: env.String("CALLBACK_BASE_URL", "http://localhost:8080/api/v1/payments/callbacks"),

		MockGatewayPageURL: env.String("MOCK_GATEWAY_PAGE_URL", "http://localhost:8080/api/v1/payments/mock-gateway"),
		MockGatewaySecret:  env.String("MOCK_GATEWAY_SECRET", ""),

		TTL:              env.Duration("PAYMENT_TTL", 20*time.Minute),
		VerifyAfter:      env.Duration("VERIFY_AFTER", 15*time.Minute),
		VerifyInterval:   env.Duration("VERIFY_INTERVAL", time.Minute),
		RefundInterval:   env.Duration("REFUND_INTERVAL", 15*time.Second),
		ReconcileHourUTC: env.Int("RECONCILE_HOUR_UTC", 22),

		JWKSURL:     env.String("JWKS_URL", "http://identity-service:8101/.well-known/jwks.json"),
		JWTIssuer:   env.String("JWT_ISSUER", "platform-identity"),
		JWTAudience: env.String("JWT_AUDIENCE", "platform"),
	}
	// The simulated bank is on by default everywhere except production.
	c.MockGatewayEnabled = env.Bool("MOCK_GATEWAY_ENABLED", c.Environment != "prod")

	var errs []error
	if c.DatabaseURL == "" {
		errs = append(errs, errors.New("DATABASE_URL is required"))
	}
	if c.RabbitURL == "" {
		errs = append(errs, errors.New("RABBITMQ_URL is required"))
	}
	if c.ReconcileHourUTC < 0 || c.ReconcileHourUTC > 23 {
		errs = append(errs, errors.New("RECONCILE_HOUR_UTC must be 0..23"))
	}
	if c.MockGatewayEnabled && c.Environment == "prod" {
		errs = append(errs, errors.New("MOCK_GATEWAY_ENABLED must be false in prod"))
	}
	if c.TTL >= 30*time.Minute {
		// order-service cancels unpaid orders after 30 minutes; a payment
		// must close before that.
		errs = append(errs, errors.New("PAYMENT_TTL must be shorter than 30m"))
	}
	al, err := ParseAllowlist(env.String("CALLBACK_IP_ALLOWLIST", ""))
	if err != nil {
		errs = append(errs, err)
	}
	c.CallbackAllowlist = al
	return c, errors.Join(errs...)
}

// ParseAllowlist reads "gw=1.2.3.0/24,5.6.7.8;gw2=10.0.0.0/8".
func ParseAllowlist(s string) (map[string][]netip.Prefix, error) {
	out := map[string][]netip.Prefix{}
	for _, part := range strings.Split(s, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		gw, list, ok := strings.Cut(part, "=")
		if !ok || strings.TrimSpace(gw) == "" {
			return nil, fmt.Errorf("CALLBACK_IP_ALLOWLIST: %q must look like gateway=cidr,cidr", part)
		}
		for _, c := range strings.Split(list, ",") {
			c = strings.TrimSpace(c)
			if c == "" {
				continue
			}
			if !strings.Contains(c, "/") {
				a, err := netip.ParseAddr(c)
				if err != nil {
					return nil, fmt.Errorf("CALLBACK_IP_ALLOWLIST: %w", err)
				}
				c = netip.PrefixFrom(a, a.BitLen()).String()
			}
			p, err := netip.ParsePrefix(c)
			if err != nil {
				return nil, fmt.Errorf("CALLBACK_IP_ALLOWLIST: %w", err)
			}
			out[strings.TrimSpace(gw)] = append(out[strings.TrimSpace(gw)], p.Masked())
		}
	}
	return out, nil
}
