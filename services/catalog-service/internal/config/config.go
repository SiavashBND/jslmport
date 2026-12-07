// Package config loads catalog-service configuration from the environment.
package config

import (
	"errors"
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
	RedisAddr      string
	RedisPassword  string
	CacheTTL       time.Duration

	// Service tokens on /internal are verified against identity's JWKS.
	JWKSURL     string
	JWTIssuer   string
	JWTAudience string
}

func Load() (Config, error) {
	c := Config{
		ServiceName:  "catalog-service",
		Version:      env.String("SERVICE_VERSION", "dev"),
		Environment:  env.String("ENVIRONMENT", "dev"),
		HTTPAddr:     env.String("HTTP_ADDR", ":8102"),
		LogLevel:     env.String("LOG_LEVEL", "info"),
		OTLPEndpoint: env.String("OTEL_EXPORTER_OTLP_ENDPOINT", ""),
		SampleRatio:  env.Float("OTEL_TRACES_SAMPLER_RATIO", 1.0),

		DatabaseURL:    env.String("DATABASE_URL", ""),
		MigrateOnStart: env.Bool("MIGRATE_ON_START", false),
		RedisAddr:      env.String("REDIS_ADDR", "redis:6379"),
		RedisPassword:  env.String("REDIS_PASSWORD", ""),
		CacheTTL:       env.Duration("CACHE_TTL", 5*time.Minute),

		JWKSURL:     env.String("JWKS_URL", "http://identity-service:8101/.well-known/jwks.json"),
		JWTIssuer:   env.String("JWT_ISSUER", "platform-identity"),
		JWTAudience: env.String("JWT_AUDIENCE", "platform"),
	}
	var errs []error
	if c.DatabaseURL == "" {
		errs = append(errs, errors.New("DATABASE_URL is required"))
	}
	if c.JWKSURL == "" {
		errs = append(errs, errors.New("JWKS_URL is required"))
	}
	return c, errors.Join(errs...)
}
