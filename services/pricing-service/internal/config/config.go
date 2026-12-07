// Package config loads pricing-service configuration from the environment.
package config

import (
	"errors"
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
	CatalogURL     string

	PayCurrencies []string
	RoundIRRTo    int64 // rials; the final IRR total is rounded up to a multiple of this
	QuoteTTL      time.Duration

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
	if len(c.PayCurrencies) == 0 {
		errs = append(errs, errors.New("PAY_CURRENCIES must list at least one currency"))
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
