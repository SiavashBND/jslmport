// Package config loads order-service configuration from the environment.
package config

import (
	"errors"
	"fmt"
	"os"
	"strconv"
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
	// PayCurrency is the one currency orders are paid in (Iran: IRR). The
	// amount limits below are in its smallest unit.
	PayCurrency string
	// AutoRefundMax: after a definitive top-up failure, refunds up to this
	// amount go out without a person; above it one admin must approve.
	// 0 means every refund needs approval. IRR default: 100,000 toman
	// (business decision, stage 7), from AUTO_REFUND_MAX_TOMAN.
	AutoRefundMax    int64
	ReconcileHourUTC int

	// Fraud-control limits (ADR-0011).
	UserDailyOrders      int
	UserDailyAmount      int64 // in PayCurrency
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

		DispatchInterval: env.Duration("DISPATCH_INTERVAL", 2*time.Second),
		ReconcileHourUTC: env.Int("RECONCILE_HOUR_UTC", 23),

		UserDailyOrders:      env.Int("RISK_USER_DAILY_ORDERS", 10),
		RecipientDailyOrders: env.Int("RISK_RECIPIENT_DAILY_ORDERS", 5),
		RecipientDailyUsers:  env.Int("RISK_RECIPIENT_DAILY_USERS", 3),
		BurstOrders:          env.Int("RISK_BURST_ORDERS", 3),
		BurstWindow:          env.Duration("RISK_BURST_WINDOW", 5*time.Minute),

		JWKSURL:     env.String("JWKS_URL", "http://identity-service:8101/.well-known/jwks.json"),
		JWTIssuer:   env.String("JWT_ISSUER", "platform-identity"),
		JWTAudience: env.String("JWT_AUDIENCE", "platform"),
	}
	c.PayCurrency = env.String("PAY_CURRENCY", money.IRR)
	// Iran keeps its existing variables; any other currency must set the limits explicitly.
	c.AutoRefundMax = amountEnv("AUTO_REFUND_MAX", c.PayCurrency, "AUTO_REFUND_MAX_TOMAN", 100_000, 10)
	c.UserDailyAmount = amountEnv("RISK_USER_DAILY_AMOUNT", c.PayCurrency, "RISK_USER_DAILY_AMOUNT_IRR", 50_000_000, 1)
	var errs []error
	if _, err := money.Exponent(c.PayCurrency); err != nil {
		errs = append(errs, fmt.Errorf("PAY_CURRENCY: %w", err))
	}
	if c.DatabaseURL == "" {
		errs = append(errs, errors.New("DATABASE_URL is required"))
	}
	if c.UserDailyOrders < 1 || c.UserDailyAmount < 1 || c.RecipientDailyOrders < 1 || c.RecipientDailyUsers < 1 ||
		c.BurstOrders < 1 || c.BurstWindow < time.Minute {
		errs = append(errs, errors.New("RISK_* limits must be positive (burst window >= 1m); RISK_USER_DAILY_AMOUNT is required outside IRR"))
	}
	if c.AutoRefundMax < 0 || c.AutoRefundMax > 10_000_000_000 {
		errs = append(errs, errors.New("AUTO_REFUND_MAX must be 0..1e10 (minor units); required outside IRR"))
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

// amountEnv reads an amount in the smallest unit of cur from key. When key is
// unset and cur is IRR, it falls back to the older Iran variable irrKey
// (irrDef, times mul to reach rial). Otherwise it returns -1, which fails validation.
func amountEnv(key, cur, irrKey string, irrDef, mul int64) int64 {
	if v, ok := os.LookupEnv(key); ok && strings.TrimSpace(v) != "" { // compose passes unset values as ""
		n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		if err != nil {
			return -1
		}
		return n
	}
	if cur == money.IRR {
		return int64(env.Int(irrKey, int(irrDef))) * mul
	}
	return -1
}
