// Package config loads provider-engine settings from the environment.
// Secrets (service client secret, supplier keys) come from files mounted
// as Docker secrets, never from code or images.
package config

import (
	"errors"
	"fmt"
	"net/netip"
	"os"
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

	CatalogURL       string
	IdentityURL      string
	ClientID         string
	ClientSecretFile string

	// CallbackAllowlist: "provider=cidr,cidr;provider2=cidr" (empty: no IP restriction).
	CallbackAllowlist map[string][]netip.Prefix

	MockProviderEnabled bool
	MockProviderSecret  string

	CallTimeout     time.Duration
	FirstPollAfter  time.Duration
	EscalateAfter   time.Duration
	WorkerInterval  time.Duration
	HealthInterval  time.Duration
	RatePerSecond   float64
	Burst           int
	BreakerFailures int
	BreakerOpenFor  time.Duration
	// ReconcileHourUTC: the nightly reconciliation of the previous UTC day
	// starts at this hour.
	ReconcileHourUTC int

	JWKSURL     string
	JWTIssuer   string
	JWTAudience string
}

func Load() (Config, error) {
	c := Config{
		ServiceName:  "provider-engine",
		Version:      env.String("SERVICE_VERSION", "dev"),
		Environment:  env.String("ENVIRONMENT", "dev"),
		HTTPAddr:     env.String("HTTP_ADDR", ":8106"),
		LogLevel:     env.String("LOG_LEVEL", "info"),
		OTLPEndpoint: env.String("OTEL_EXPORTER_OTLP_ENDPOINT", ""),
		SampleRatio:  env.Float("OTEL_TRACES_SAMPLER_RATIO", 1.0),

		DatabaseURL:    env.String("DATABASE_URL", ""),
		MigrateOnStart: env.Bool("MIGRATE_ON_START", false),
		RabbitURL:      env.String("RABBITMQ_URL", ""),

		CatalogURL:       env.String("CATALOG_URL", "http://catalog-service:8102"),
		IdentityURL:      env.String("IDENTITY_URL", "http://identity-service:8101"),
		ClientID:         env.String("SERVICE_CLIENT_ID", "provider-engine"),
		ClientSecretFile: env.String("SERVICE_CLIENT_SECRET_FILE", "/run/secrets/provider_engine_client_secret"),

		MockProviderSecret: env.String("MOCK_PROVIDER_SECRET", ""),

		CallTimeout:      env.Duration("PROVIDER_TIMEOUT", 8*time.Second),
		FirstPollAfter:   env.Duration("FIRST_POLL_AFTER", 30*time.Second),
		EscalateAfter:    env.Duration("ESCALATE_UNKNOWN_AFTER", 12*time.Hour),
		WorkerInterval:   env.Duration("WORKER_INTERVAL", time.Second),
		HealthInterval:   env.Duration("HEALTH_INTERVAL", 30*time.Second),
		RatePerSecond:    env.Float("PROVIDER_RATE_PER_SECOND", 20),
		Burst:            env.Int("PROVIDER_RATE_BURST", 10),
		BreakerFailures:  env.Int("BREAKER_FAILURES", 5),
		BreakerOpenFor:   env.Duration("BREAKER_OPEN_FOR", 30*time.Second),
		ReconcileHourUTC: env.Int("RECONCILE_HOUR_UTC", 22), // 01:30 in Tehran, 02:30 in Kabul

		JWKSURL:     env.String("JWKS_URL", "http://identity-service:8101/.well-known/jwks.json"),
		JWTIssuer:   env.String("JWT_ISSUER", "platform-identity"),
		JWTAudience: env.String("JWT_AUDIENCE", "platform"),
	}
	// The simulated supplier is on by default everywhere except production.
	c.MockProviderEnabled = env.Bool("MOCK_PROVIDER_ENABLED", c.Environment != "prod")

	var errs []error
	if c.DatabaseURL == "" {
		errs = append(errs, errors.New("DATABASE_URL is required"))
	}
	if c.RabbitURL == "" {
		errs = append(errs, errors.New("RABBITMQ_URL is required"))
	}
	if c.MockProviderEnabled && c.Environment == "prod" {
		errs = append(errs, errors.New("MOCK_PROVIDER_ENABLED must be false in prod"))
	}
	if c.CallTimeout <= 0 || c.CallTimeout > 30*time.Second {
		errs = append(errs, errors.New("PROVIDER_TIMEOUT must be between 0 and 30s"))
	}
	if c.ReconcileHourUTC < 0 || c.ReconcileHourUTC > 23 {
		errs = append(errs, errors.New("RECONCILE_HOUR_UTC must be 0..23"))
	}
	// Business decision (stage 7): 12h before a person is called in. Below
	// the first poll it would escalate before the supplier was even asked.
	if c.EscalateAfter < c.FirstPollAfter || c.EscalateAfter > 7*24*time.Hour {
		errs = append(errs, errors.New("ESCALATE_UNKNOWN_AFTER must be between FIRST_POLL_AFTER and 168h"))
	}
	if c.BreakerFailures < 1 {
		errs = append(errs, errors.New("BREAKER_FAILURES must be at least 1"))
	}
	al, err := ParseAllowlist(env.String("CALLBACK_IP_ALLOWLIST", ""))
	if err != nil {
		errs = append(errs, err)
	}
	c.CallbackAllowlist = al
	return c, errors.Join(errs...)
}

func (c Config) ClientSecret() (string, error) {
	b, err := os.ReadFile(c.ClientSecretFile)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

// ParseAllowlist reads "provider=1.2.3.0/24,5.6.7.8;other=10.0.0.0/8".
func ParseAllowlist(s string) (map[string][]netip.Prefix, error) {
	out := map[string][]netip.Prefix{}
	for _, part := range strings.Split(s, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		name, list, ok := strings.Cut(part, "=")
		name = strings.TrimSpace(name)
		if !ok || name == "" {
			return nil, fmt.Errorf("CALLBACK_IP_ALLOWLIST: %q must look like provider=cidr,cidr", part)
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
			out[name] = append(out[name], p.Masked())
		}
	}
	return out, nil
}
