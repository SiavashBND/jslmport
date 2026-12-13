// Command server runs identity-service.
//
//	server                 serve HTTP (+ outbox relay)
//	server migrate up      apply migrations
//	server migrate down N  roll back N migrations
//	server migrate version
//	server service-token -sub NAME -scope a,b [-ttl 1h]
//	                       print a service-account JWT (operator/dev tool)
package main

import (
	"context"
	"crypto/rsa"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/redis/go-redis/extra/redisotel/v9"
	"github.com/redis/go-redis/v9"

	httpadapter "github.com/siavashbnd/jslmport/services/identity-service/internal/adapters/http"
	"github.com/siavashbnd/jslmport/services/identity-service/internal/adapters/postgres"
	"github.com/siavashbnd/jslmport/services/identity-service/internal/adapters/redisstore"
	"github.com/siavashbnd/jslmport/services/identity-service/internal/adapters/sms"
	"github.com/siavashbnd/jslmport/services/identity-service/internal/adapters/svcclients"
	"github.com/siavashbnd/jslmport/services/identity-service/internal/adapters/token"
	"github.com/siavashbnd/jslmport/services/identity-service/internal/app"
	"github.com/siavashbnd/jslmport/services/identity-service/internal/config"
	"github.com/siavashbnd/jslmport/services/identity-service/migrations"
	"github.com/siavashbnd/jslmport/shared/go/auth"
	"github.com/siavashbnd/jslmport/shared/go/env"
	"github.com/siavashbnd/jslmport/shared/go/health"
	"github.com/siavashbnd/jslmport/shared/go/logger"
	"github.com/siavashbnd/jslmport/shared/go/migrator"
	"github.com/siavashbnd/jslmport/shared/go/otelx"
	"github.com/siavashbnd/jslmport/shared/go/outbox"
	"github.com/siavashbnd/jslmport/shared/go/pgxutil"
	"github.com/siavashbnd/jslmport/shared/go/rabbitmq"
	"github.com/siavashbnd/jslmport/shared/go/ratelimit"
	"github.com/siavashbnd/jslmport/shared/go/server"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		if err := server.Probe(env.String("HTTP_ADDR", ":8101")); err != nil {
			os.Exit(1)
		}
		return
	}
	if err := run(os.Args[1:]); err != nil {
		slog.Error("fatal", "error", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) > 0 && args[0] == "service-token" {
		return serviceToken(args[1:])
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	log := logger.New(cfg.ServiceName, cfg.LogLevel, os.Stdout)
	slog.SetDefault(log)

	if len(args) > 0 && args[0] == "migrate" {
		return migrate(cfg, args[1:])
	}
	if cfg.MigrateOnStart {
		if err := migrator.Up(migrations.FS, cfg.DatabaseURL); err != nil {
			return err
		}
		log.Info("migrations applied")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	shutdownTracing, err := otelx.Setup(ctx, otelx.Config{
		ServiceName: cfg.ServiceName, ServiceVersion: cfg.Version, Environment: cfg.Environment,
		Endpoint: cfg.OTLPEndpoint, SampleRatio: cfg.SampleRatio,
	})
	if err != nil {
		return err
	}
	defer func() { _ = shutdownTracing(context.Background()) }()

	pool, err := pgxutil.Connect(ctx, cfg.DatabaseURL)
	if err != nil {
		return fmt.Errorf("postgres: %w", err)
	}
	defer pool.Close()

	rdb := redis.NewClient(&redis.Options{Addr: cfg.RedisAddr, Password: cfg.RedisPassword})
	if err := redisotel.InstrumentTracing(rdb); err != nil {
		return err
	}
	defer rdb.Close()

	mq := rabbitmq.NewConn(cfg.RabbitURL)
	defer mq.Close()

	privKey, err := token.LoadPrivateKey(cfg.JWTPrivateKeyFile)
	if err != nil {
		return fmt.Errorf("jwt key: %w", err)
	}
	var extra []*rsa.PublicKey
	for _, f := range cfg.JWTExtraPublicKeys {
		k, err := token.LoadPublicKey(f)
		if err != nil {
			return fmt.Errorf("jwt extra key %s: %w", f, err)
		}
		extra = append(extra, k)
	}
	signer, err := token.NewSigner(privKey, cfg.JWTIssuer, cfg.JWTAudience, cfg.AccessTTL, extra...)
	if err != nil {
		return err
	}

	// Manual dependency injection.
	repo := postgres.New(pool)
	mockSMS := &sms.Mock{Client: rdb, Log: log}
	revocations := redisstore.Revocations{Client: rdb}
	authSvc := &app.AuthService{
		Cfg: app.AuthConfig{
			AllowedCountries: cfg.AllowedCountries, OTPLength: cfg.OTPLength, OTPTTL: cfg.OTPTTL,
			OTPMaxAttempts: cfg.OTPMaxAttempts, OTPPepper: []byte(cfg.OTPPepper),
			OTPLimits: []ratelimit.Limit{
				{Name: "otp-1m", Max: cfg.OTPPerMinute, Window: time.Minute},
				{Name: "otp-1h", Max: cfg.OTPPerHour, Window: time.Hour},
			},
			AccessTTL: cfg.AccessTTL, RefreshTTL: cfg.RefreshTTL,
			DeviceOTPLimits: []ratelimit.Limit{
				{Name: "otp-dev-1m", Max: cfg.OTPPerMinute, Window: time.Minute},
				{Name: "otp-dev-1h", Max: cfg.OTPPerHour, Window: time.Hour},
				{Name: "otp-dev-1d", Max: cfg.OTPDevicePerDay, Window: 24 * time.Hour},
			},
			LockAfterFailures: cfg.LockAfterFailures, LockWindow: cfg.LockWindow, LockFor: cfg.LockFor,
			RegistrationIPLimits:     []ratelimit.Limit{{Name: "reg-ip-1d", Max: cfg.RegistrationsPerIP, Window: 24 * time.Hour}},
			RegistrationDeviceLimits: []ratelimit.Limit{{Name: "reg-dev-1d", Max: cfg.RegistrationsPerDev, Window: 24 * time.Hour}},
		},
		Repo: repo, OTP: redisstore.OTPStore{Client: rdb}, Limiter: &ratelimit.Limiter{Client: rdb},
		SMS: mockSMS, Tokens: signer, Revoked: revocations, Locks: redisstore.Locks{Client: rdb}, Log: log,
	}
	handler := &httpadapter.Handler{
		Auth:     authSvc,
		Users:    &app.UserService{Repo: repo},
		Verifier: &auth.Verifier{Keys: signer.KeySet(), Issuer: cfg.JWTIssuer, Audience: cfg.JWTAudience},
		JWKS:     signer.JWKS,
	}
	if cfg.ServiceClientsFile != "" {
		reg, err := svcclients.Load(cfg.ServiceClientsFile)
		if err != nil {
			return err
		}
		handler.ServiceClients, handler.ServiceTokens, handler.ServiceTokenTTL = reg, signer, cfg.ServiceTokenTTL
	}
	if cfg.DevTools() {
		handler.DevSMS = mockSMS
		log.Warn("dev tools enabled: mock SMS inbox at /internal/v1/dev/sms/last")
	}

	relay := &outbox.Relay{DB: pool, Publisher: &rabbitmq.Publisher{Conn: mq}, Logger: log}
	go relay.Run(ctx)

	router := server.NewRouter(log, map[string]health.Checker{
		"postgres": pool.Ping,
		"redis":    func(ctx context.Context) error { return rdb.Ping(ctx).Err() },
		"rabbitmq": mq.Ping,
	})
	handler.Routes(router)
	return server.Run(ctx, log, server.New(cfg.HTTPAddr, router))
}

func migrate(cfg config.Config, args []string) error {
	cmd := "up"
	if len(args) > 0 {
		cmd = args[0]
	}
	switch cmd {
	case "up":
		if err := migrator.Up(migrations.FS, cfg.DatabaseURL); err != nil {
			return err
		}
	case "down":
		n := 1
		if len(args) > 1 {
			if v, err := strconv.Atoi(args[1]); err == nil {
				n = v
			}
		}
		if err := migrator.Down(migrations.FS, cfg.DatabaseURL, n); err != nil {
			return err
		}
	case "version":
	default:
		return fmt.Errorf("unknown migrate command %q (up|down N|version)", cmd)
	}
	v, dirty, err := migrator.Version(migrations.FS, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	slog.Info("migration status", "version", v, "dirty", dirty)
	return nil
}

// serviceToken prints a short-lived service-account token signed with the
// identity key. It needs only the key file, so it can run inside the
// container (`docker compose exec identity-service /server service-token …`).
// Admin service accounts with managed credentials arrive in M1.9.
func serviceToken(args []string) error {
	fs := flag.NewFlagSet("service-token", flag.ContinueOnError)
	sub := fs.String("sub", "", "subject (service account name)")
	scope := fs.String("scope", "", "comma-separated scopes, e.g. catalog:write")
	ttl := fs.Duration("ttl", time.Hour, "lifetime (max 24h)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	key, err := token.LoadPrivateKey(env.String("JWT_PRIVATE_KEY_FILE", "/run/secrets/identity_jwt_key"))
	if err != nil {
		return fmt.Errorf("jwt key: %w", err)
	}
	signer, err := token.NewSigner(key, env.String("JWT_ISSUER", "platform-identity"), env.String("JWT_AUDIENCE", "platform"), time.Minute)
	if err != nil {
		return err
	}
	var scopes []string
	for _, s := range strings.Split(*scope, ",") {
		if s = strings.TrimSpace(s); s != "" {
			scopes = append(scopes, s)
		}
	}
	t, err := signer.IssueService(*sub, scopes, *ttl)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(os.Stdout, t)
	return err
}
