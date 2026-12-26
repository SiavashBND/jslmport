// Package config loads pricing-service configuration from the environment.
package config

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/siavashbnd/jslmport/shared/go/env"
	"github.com/siavashbnd/jslmport/shared/go/money"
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
	CatalogURL     string

	PayCurrencies []string
	RoundIRRTo    int64 // rials; the final IRR total is rounded up to a multiple of this
	QuoteTTL      time.Duration

	// Manual rate changes (decision 2026-12): AFN per USD from Da Afghanistan
	// Bank, the toman rate compared with Bonbast, alert above 2%.
	FxAFNSource       string
	FxReferenceSource string
	FxAlertBPS        int
	FxMaxInputAge     time.Duration
	FxMaxValidity     time.Duration

	JWKSURL     string
	JWTIssuer   string
	JWTAudience string
}

func Load() (Config, error) {
	c := Config{
		ServiceName:  "pricing-service",
		Version:      env.String("SERVICE_VERSION", "dev"),
		Environment:  env.String("ENVIRONMENT", "dev"),
		HTTPAddr:     env.String("HTTP_ADDR", ":8103"),
		LogLevel:     env.String("LOG_LEVEL", "info"),
		OTLPEndpoint: env.String("OTEL_EXPORTER_OTLP_ENDPOINT", ""),
		SampleRatio:  env.Float("OTEL_TRACES_SAMPLER_RATIO", 1.0),

		DatabaseURL:    env.String("DATABASE_URL", ""),
		MigrateOnStart: env.Bool("MIGRATE_ON_START", false),
		CatalogURL:     env.String("CATALOG_URL", "http://catalog-service:8102"),

		PayCurrencies: list(env.String("PAY_CURRENCIES", "IRR")),
		RoundIRRTo:    int64(env.Int("ROUND_IRR_TO", 1000)),
		QuoteTTL:      env.Duration("QUOTE_TTL", 10*time.Minute),

		FxAFNSource:       env.String("FX_AFN_SOURCE", "dab"),
		FxReferenceSource: env.String("FX_REFERENCE_SOURCE", "bonbast"),
		FxAlertBPS:        env.Int("FX_REFERENCE_ALERT_BPS", 200),
		FxMaxInputAge:     env.Duration("FX_INPUT_MAX_AGE", 24*time.Hour),
		FxMaxValidity:     env.Duration("FX_MAX_VALIDITY", 7*24*time.Hour),

		JWKSURL:     env.String("JWKS_URL", "http://identity-service:8101/.well-known/jwks.json"),
		JWTIssuer:   env.String("JWT_ISSUER", "platform-identity"),
		JWTAudience: env.String("JWT_AUDIENCE", "platform"),
	}
	var errs []error
	if c.DatabaseURL == "" {
		errs = append(errs, errors.New("DATABASE_URL is required"))
	}
	if c.RoundIRRTo < 1 {
		errs = append(errs, errors.New("ROUND_IRR_TO must be at least 1"))
	}
	if c.FxAlertBPS < 1 || c.FxAlertBPS > 5000 {
		errs = append(errs, errors.New("FX_REFERENCE_ALERT_BPS must be 1..5000 (200 = 2%)"))
	}
	if strings.TrimSpace(c.FxAFNSource) == "" || strings.TrimSpace(c.FxReferenceSource) == "" ||
		strings.EqualFold(c.FxAFNSource, c.FxReferenceSource) {
		errs = append(errs, errors.New("FX_AFN_SOURCE and FX_REFERENCE_SOURCE are required and must differ"))
	}
	if c.FxMaxInputAge < time.Minute || c.FxMaxInputAge > 7*24*time.Hour {
		errs = append(errs, errors.New("FX_INPUT_MAX_AGE must be 1m..168h"))
	}
	if c.FxMaxValidity < time.Hour || c.FxMaxValidity > 90*24*time.Hour {
		errs = append(errs, errors.New("FX_MAX_VALIDITY must be 1h..2160h"))
	}
	if len(c.PayCurrencies) == 0 {
		errs = append(errs, errors.New("PAY_CURRENCIES must list at least one currency"))
	}
	for _, cur := range c.PayCurrencies {
		if _, err := money.Exponent(cur); err != nil {
			errs = append(errs, fmt.Errorf("PAY_CURRENCIES: %w", err))
		}
	}
	return c, errors.Join(errs...)
}

func list(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
