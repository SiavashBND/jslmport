// Package config loads notification-service configuration from the environment.
package config

import (
	"errors"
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

	OrderURL    string
	IdentityURL string

	ClientID         string
	ClientSecretFile string

	// SMSProvider: "mock" until a real provider is contracted (M1.11).
	SMSProvider string
	// SupportPhone fills {support_phone} in texts that show it. The default
	// is a placeholder until the real number is set (only in settings).
	SupportPhone string
	// SMSLanguages: SMS is sent only in these languages (decision of 2026-12:
	// English only). A buyer whose language is not listed gets English.
	SMSLanguages []string
	// MessagesFile: this deployment's texts (languages, currency). Empty: the
	// built-in Iran file. SMS_LANGUAGES is checked against its languages at startup.
	MessagesFile string
	// UnderReviewDelay: the "being checked" SMS goes only if the top-up is
	// still unresolved this long after the supplier's answer went missing.
	UnderReviewDelay time.Duration
	SendInterval     time.Duration
	MaxAttempts      int
	// MaxAge: a message due longer ago than this is no longer sent.
	MaxAge time.Duration

	JWKSURL     string
	JWTIssuer   string
	JWTAudience string
}

func Load() (Config, error) {
	c := Config{
		ServiceName:  "notification-service",
		Version:      env.String("SERVICE_VERSION", "dev"),
		Environment:  env.String("ENVIRONMENT", "dev"),
		HTTPAddr:     env.String("HTTP_ADDR", ":8107"),
		LogLevel:     env.String("LOG_LEVEL", "info"),
		OTLPEndpoint: env.String("OTEL_EXPORTER_OTLP_ENDPOINT", ""),
		SampleRatio:  env.Float("OTEL_TRACES_SAMPLER_RATIO", 1.0),

		DatabaseURL:    env.String("DATABASE_URL", ""),
		MigrateOnStart: env.Bool("MIGRATE_ON_START", false),
		RabbitURL:      env.String("RABBITMQ_URL", ""),

		OrderURL:    env.String("ORDER_URL", "http://order-service:8104"),
		IdentityURL: env.String("IDENTITY_URL", "http://identity-service:8101"),

		ClientID:         env.String("SERVICE_CLIENT_ID", "notification-service"),
		ClientSecretFile: env.String("SERVICE_CLIENT_SECRET_FILE", "/run/secrets/notification_service_client_secret"),

		SMSProvider:      env.String("SMS_PROVIDER", "mock"),
		SupportPhone:     env.String("SUPPORT_PHONE", DefaultSupportPhone),
		SMSLanguages:     splitList(env.String("SMS_LANGUAGES", "en")),
		MessagesFile:     env.String("MESSAGES_FILE", ""),
		UnderReviewDelay: env.Duration("UNDER_REVIEW_SMS_DELAY", 10*time.Minute),
		SendInterval:     env.Duration("SEND_INTERVAL", time.Second),
		MaxAttempts:      env.Int("SMS_MAX_ATTEMPTS", 8),
		MaxAge:           env.Duration("SMS_MAX_AGE", 24*time.Hour),

		JWKSURL:     env.String("JWKS_URL", "http://identity-service:8101/.well-known/jwks.json"),
		JWTIssuer:   env.String("JWT_ISSUER", "platform-identity"),
		JWTAudience: env.String("JWT_AUDIENCE", "platform"),
	}
	var errs []error
	if c.DatabaseURL == "" {
		errs = append(errs, errors.New("DATABASE_URL is required"))
	}
	if c.RabbitURL == "" {
		errs = append(errs, errors.New("RABBITMQ_URL is required"))
	}
	switch {
	case c.SMSProvider != "mock":
		errs = append(errs, errors.New("SMS_PROVIDER: only \"mock\" exists until a real provider is contracted (M1.11)"))
	case c.Environment == "prod":
		errs = append(errs, errors.New("SMS_PROVIDER=mock is not allowed in prod"))
	}
	if len(c.SMSLanguages) == 0 {
		errs = append(errs, errors.New("SMS_LANGUAGES must list at least one language"))
	}
	if strings.TrimSpace(c.SupportPhone) == "" {
		errs = append(errs, errors.New("SUPPORT_PHONE must not be empty"))
	}
	if c.UnderReviewDelay < 0 || c.UnderReviewDelay > 24*time.Hour {
		errs = append(errs, errors.New("UNDER_REVIEW_SMS_DELAY must be 0..24h"))
	}
	if c.SendInterval < 100*time.Millisecond {
		errs = append(errs, errors.New("SEND_INTERVAL must be >= 100ms"))
	}
	if c.MaxAttempts < 1 || c.MaxAttempts > 50 {
		errs = append(errs, errors.New("SMS_MAX_ATTEMPTS must be 1..50"))
	}
	if c.MaxAge < time.Hour {
		errs = append(errs, errors.New("SMS_MAX_AGE must be at least 1h"))
	}
	return c, errors.Join(errs...)
}

// ClientSecret reads the service-account secret from its secret file.
func (c Config) ClientSecret() (string, error) {
	b, err := os.ReadFile(c.ClientSecretFile)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

// DefaultSupportPhone is a placeholder until the real support number is set
// with SUPPORT_PHONE.
const DefaultSupportPhone = "021-0000-0000"

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
