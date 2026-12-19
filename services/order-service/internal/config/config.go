// Package config loads order-service configuration from the environment.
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

	PricingURL  string
	CatalogURL  string
	IdentityURL string
	PaymentURL  string
	ProviderURL string
	// PaymentReturnURL: the app page users land on after the gateway.
	PaymentReturnURL string

	// Service account used to call pricing-service.
	ClientID         string
	ClientSecretFile string

	ExpiryInterval time.Duration
	StuckAfter     time.Duration

	// Saga (ADR-0013).
	DispatchInterval time.Duration
	// AutoRefundMaxToman: after a definitive top-up failure, refunds up to
	// this amount (toman) go out without a person; above it one admin must
	// approve. Default 100,000 toman (business decision, stage 7); 0 means
	// every refund needs approval.
	AutoRefundMaxToman int64
	ReconcileHourUTC   int

	// Fraud-control limits (ADR-0011).
	UserDailyOrders      int
	UserDailyAmountIRR   int64
	RecipientDailyOrders int
	RecipientDailyUsers  int
	BurstOrders          int
	BurstWindow          time.Duration

	JWKSURL     string
	JWTIssuer   string
	JWTAudience string
}

func Load() (Config, error) {
	c := Config{
		ServiceName:  "order-service",
		Version:      env.String("SERVICE_VERSION", "dev"),
		Environment:  env.String("ENVIRONMENT", "dev"),
		HTTPAddr:     env.String("HTTP_ADDR", ":8104"),
		LogLevel:     env.String("LOG_LEVEL", "info"),
		OTLPEndpoint: env.String("OTEL_EXPORTER_OTLP_ENDPOINT", ""),
		SampleRatio:  env.Float("OTEL_TRACES_SAMPLER_RATIO", 1.0),

		DatabaseURL:    env.String("DATABASE_URL", ""),
		MigrateOnStart: env.Bool("MIGRATE_ON_START", false),
		RabbitURL:      env.String("RABBITMQ_URL", ""),

		PricingURL:  env.String("PRICING_URL", "http://pricing-service:8103"),
		CatalogURL:  env.String("CATALOG_URL", "http://catalog-service:8102"),
		IdentityURL: env.String("IDENTITY_URL", "http://identity-service:8101"),
		PaymentURL:  env.String("PAYMENT_URL", "http://payment-service:8105"),
		ProviderURL: env.String("PROVIDER_URL", "http://provider-engine:8106"),

		PaymentReturnURL: env.String("PAYMENT_RETURN_URL", "http://localhost:8080/demo/"),

		ClientID:         env.String("SERVICE_CLIENT_ID", "order-service"),
		ClientSecretFile: env.String("SERVICE_CLIENT_SECRET_FILE", "/run/secrets/order_service_client_secret"),

		ExpiryInterval: env.Duration("EXPIRY_INTERVAL", time.Minute),
		StuckAfter:     env.Duration("STUCK_AFTER", 10*time.Minute),

		DispatchInterval:   env.Duration("DISPATCH_INTERVAL", 2*time.Second),
		AutoRefundMaxToman: int64(env.Int("AUTO_REFUND_MAX_TOMAN", 100_000)),
		ReconcileHourUTC:   env.Int("RECONCILE_HOUR_UTC", 23),

		UserDailyOrders:      env.Int("RISK_USER_DAILY_ORDERS", 10),
		UserDailyAmountIRR:   int64(env.Int("RISK_USER_DAILY_AMOUNT_IRR", 50_000_000)),
		RecipientDailyOrders: env.Int("RISK_RECIPIENT_DAILY_ORDERS", 5),
		RecipientDailyUsers:  env.Int("RISK_RECIPIENT_DAILY_USERS", 3),
		BurstOrders:          env.Int("RISK_BURST_ORDERS", 3),
		BurstWindow:          env.Duration("RISK_BURST_WINDOW", 5*time.Minute),

		JWKSURL:     env.String("JWKS_URL", "http://identity-service:8101/.well-known/jwks.json"),
		JWTIssuer:   env.String("JWT_ISSUER", "platform-identity"),
		JWTAudience: env.String("JWT_AUDIENCE", "platform"),
	}
	var errs []error
	if c.DatabaseURL == "" {
		errs = append(errs, errors.New("DATABASE_URL is required"))
	}
	if c.UserDailyOrders < 1 || c.UserDailyAmountIRR < 1 || c.RecipientDailyOrders < 1 || c.RecipientDailyUsers < 1 ||
		c.BurstOrders < 1 || c.BurstWindow < time.Minute {
		errs = append(errs, errors.New("RISK_* limits must be positive (burst window >= 1m)"))
	}
	if c.AutoRefundMaxToman < 0 || c.AutoRefundMaxToman > 1_000_000_000 {
		errs = append(errs, errors.New("AUTO_REFUND_MAX_TOMAN must be 0..1e9"))
	}
	if c.ReconcileHourUTC < 0 || c.ReconcileHourUTC > 23 {
		errs = append(errs, errors.New("RECONCILE_HOUR_UTC must be 0..23"))
	}
	if c.DispatchInterval < 100*time.Millisecond {
		errs = append(errs, errors.New("DISPATCH_INTERVAL must be >= 100ms"))
	}
	if c.RabbitURL == "" {
		errs = append(errs, errors.New("RABBITMQ_URL is required"))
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

// AutoRefundMaxIRR is the automatic-refund ceiling in rial (1 toman = 10 rial).
func (c Config) AutoRefundMaxIRR() int64 { return c.AutoRefundMaxToman * 10 }
