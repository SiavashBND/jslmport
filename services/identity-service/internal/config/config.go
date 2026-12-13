// Package config loads identity-service configuration from the environment.
package config

import (
	"errors"
	"fmt"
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
	RedisAddr      string
	RedisPassword  string
	RabbitURL      string

	JWTPrivateKeyFile  string
	JWTExtraPublicKeys []string
	JWTIssuer          string
	JWTAudience        string
	AccessTTL          time.Duration
	RefreshTTL         time.Duration

	AllowedCountries []string
	OTPLength        int
	OTPTTL           time.Duration
	OTPMaxAttempts   int
	OTPPepper        string
	OTPPerMinute     int
	OTPPerHour       int

	// Abuse protection.
	OTPDevicePerDay     int
	LockAfterFailures   int
	LockWindow          time.Duration
	LockFor             time.Duration
	RegistrationsPerIP  int
	RegistrationsPerDev int

	SMSProvider string // mock (M1.11 adds a real provider)

	// ServiceClientsFile lists service accounts allowed to get service
	// tokens over HTTP (secret file). Empty disables the endpoint.
	ServiceClientsFile string
	ServiceTokenTTL    time.Duration
}

func Load() (Config, error) {
	c := Config{
		ServiceName:  "identity-service",
		Version:      env.String("SERVICE_VERSION", "dev"),
		Environment:  env.String("ENVIRONMENT", "dev"),
		HTTPAddr:     env.String("HTTP_ADDR", ":8101"),
		LogLevel:     env.String("LOG_LEVEL", "info"),
		OTLPEndpoint: env.String("OTEL_EXPORTER_OTLP_ENDPOINT", ""),
		SampleRatio:  env.Float("OTEL_TRACES_SAMPLER_RATIO", 1.0),

		DatabaseURL:    env.String("DATABASE_URL", ""),
		MigrateOnStart: env.Bool("MIGRATE_ON_START", false),
		RedisAddr:      env.String("REDIS_ADDR", "redis:6379"),
		RedisPassword:  env.String("REDIS_PASSWORD", ""),
		RabbitURL:      env.String("RABBITMQ_URL", ""),

		JWTPrivateKeyFile:  env.String("JWT_PRIVATE_KEY_FILE", "/run/secrets/identity_jwt_key"),
		JWTExtraPublicKeys: list(env.String("JWT_EXTRA_PUBLIC_KEY_FILES", "")),
		JWTIssuer:          env.String("JWT_ISSUER", "platform-identity"),
		JWTAudience:        env.String("JWT_AUDIENCE", "platform"),
		AccessTTL:          env.Duration("ACCESS_TOKEN_TTL", 15*time.Minute),
		RefreshTTL:         env.Duration("REFRESH_TOKEN_TTL", 30*24*time.Hour),

		AllowedCountries: list(env.String("ALLOWED_PHONE_COUNTRIES", "IR,AF")),
		OTPLength:        env.Int("OTP_LENGTH", 6),
		OTPTTL:           env.Duration("OTP_TTL", 2*time.Minute),
		OTPMaxAttempts:   env.Int("OTP_MAX_ATTEMPTS", 5),
		OTPPepper:        env.String("OTP_PEPPER", ""),
		OTPPerMinute:     env.Int("OTP_RATE_PER_MINUTE", 1),
		OTPPerHour:       env.Int("OTP_RATE_PER_HOUR", 5),

		OTPDevicePerDay:     env.Int("OTP_RATE_PER_DEVICE_PER_DAY", 10),
		LockAfterFailures:   env.Int("LOGIN_LOCK_AFTER_FAILURES", 10),
		LockWindow:          env.Duration("LOGIN_LOCK_WINDOW", time.Hour),
		LockFor:             env.Duration("LOGIN_LOCK_DURATION", 30*time.Minute),
		RegistrationsPerIP:  env.Int("REGISTRATIONS_PER_IP_PER_DAY", 10),
		RegistrationsPerDev: env.Int("REGISTRATIONS_PER_DEVICE_PER_DAY", 2),

		SMSProvider: env.String("SMS_PROVIDER", "mock"),

		ServiceClientsFile: env.String("SERVICE_CLIENTS_FILE", ""),
		ServiceTokenTTL:    env.Duration("SERVICE_TOKEN_TTL", 10*time.Minute),
	}
	var errs []error
	if c.DatabaseURL == "" {
		errs = append(errs, errors.New("DATABASE_URL is required"))
	}
	if c.RabbitURL == "" {
		errs = append(errs, errors.New("RABBITMQ_URL is required"))
	}
	if len(c.OTPPepper) < 16 {
		errs = append(errs, errors.New("OTP_PEPPER must be at least 16 characters"))
	}
	if c.LockAfterFailures < 3 || c.LockFor < time.Minute {
		errs = append(errs, errors.New("LOGIN_LOCK_AFTER_FAILURES must be >= 3 and LOGIN_LOCK_DURATION >= 1m"))
	}
	if c.RegistrationsPerIP < 1 || c.RegistrationsPerDev < 1 || c.OTPDevicePerDay < 1 {
		errs = append(errs, errors.New("registration and device limits must be >= 1"))
	}
	if c.OTPLength < 4 || c.OTPLength > 8 {
		errs = append(errs, errors.New("OTP_LENGTH must be 4..8"))
	}
	if c.SMSProvider != "mock" {
		errs = append(errs, fmt.Errorf("SMS_PROVIDER %q not supported yet", c.SMSProvider))
	}
	if c.SMSProvider == "mock" && c.Environment == "prod" {
		errs = append(errs, errors.New("SMS_PROVIDER=mock is not allowed in prod"))
	}
	return c, errors.Join(errs...)
}

// DevTools reports whether dev-only endpoints (mock SMS inbox) are enabled.
func (c Config) DevTools() bool {
	return c.SMSProvider == "mock" && c.Environment != "prod" && c.Environment != "staging"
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
