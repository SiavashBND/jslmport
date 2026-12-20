package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/siavashbnd/jslmport/services/identity-service/internal/domain"
	"github.com/siavashbnd/jslmport/shared/go/apperr"
	"github.com/siavashbnd/jslmport/shared/go/events"
	"github.com/siavashbnd/jslmport/shared/go/mask"
	"github.com/siavashbnd/jslmport/shared/go/otelx"
	"github.com/siavashbnd/jslmport/shared/go/ratelimit"
	"github.com/siavashbnd/jslmport/shared/go/reqctx"
)

const producer = "identity-service"

// AuthConfig holds the security parameters (defaults per CLAUDE.md §2.1).
type AuthConfig struct {
	AllowedCountries []string
	OTPLength        int
	OTPTTL           time.Duration // 2m
	OTPMaxAttempts   int           // 5
	OTPPepper        []byte
	OTPLimits        []ratelimit.Limit // per phone and per IP
	AccessTTL        time.Duration     // 15m (used for revocation TTL)
	RefreshTTL       time.Duration     // 30d

	// Abuse protection (fraud controls, ADR-0011).
	// DeviceOTPLimits apply to OTP requests per device id (when the app sends one).
	DeviceOTPLimits []ratelimit.Limit
	// LockAfterFailures wrong codes within LockWindow lock the phone (and the
	// device that sent them) for LockFor. Zero disables the lockout.
	LockAfterFailures int
	LockWindow        time.Duration
	LockFor           time.Duration
	// RegistrationLimits cap new accounts per client IP and per device.
	RegistrationIPLimits     []ratelimit.Limit
	RegistrationDeviceLimits []ratelimit.Limit
}

// DefaultAbuseConfig fills the abuse-protection defaults.
func (c *AuthConfig) DefaultAbuseConfig() {
	if c.DeviceOTPLimits == nil {
		c.DeviceOTPLimits = []ratelimit.Limit{
			{Name: "otp-dev-1m", Max: 1, Window: time.Minute},
			{Name: "otp-dev-1h", Max: 5, Window: time.Hour},
			{Name: "otp-dev-1d", Max: 10, Window: 24 * time.Hour},
		}
	}
	if c.LockAfterFailures == 0 {
		c.LockAfterFailures, c.LockWindow, c.LockFor = 10, time.Hour, 30*time.Minute
	}
	if c.RegistrationIPLimits == nil {
		c.RegistrationIPLimits = []ratelimit.Limit{{Name: "reg-ip-1d", Max: 10, Window: 24 * time.Hour}}
	}
	if c.RegistrationDeviceLimits == nil {
		c.RegistrationDeviceLimits = []ratelimit.Limit{{Name: "reg-dev-1d", Max: 2, Window: 24 * time.Hour}}
	}
}

// DefaultOTPLimits: 1 per 60s and 5 per hour.
func DefaultOTPLimits() []ratelimit.Limit {
	return []ratelimit.Limit{
		{Name: "otp-1m", Max: 1, Window: time.Minute},
		{Name: "otp-1h", Max: 5, Window: time.Hour},
	}
}

type AuthService struct {
	Cfg     AuthConfig
	Repo    Repository
	OTP     OTPStore
	Limiter RateLimiter
	SMS     SMSSender
	Tokens  TokenIssuer
	Revoked Revocations
	Locks   Locks
	Log     *slog.Logger
	Now     func() time.Time
	NewID   func() uuid.UUID
}

var (
	otpRequests = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "identity_otp_requests_total", Help: "OTP requests by result.",
	}, []string{"result"})
	otpVerifications = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "identity_otp_verifications_total", Help: "OTP verifications by result.",
	}, []string{"result"})
	abuseBlocks = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "identity_abuse_blocks_total", Help: "Requests refused by abuse protection, by reason.",
	}, []string{"reason"})
	logins = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "identity_logins_total", Help: "Successful logins.",
	}, []string{"new_user"})
)

func (s *AuthService) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *AuthService) newID() uuid.UUID {
	if s.NewID != nil {
		return s.NewID()
	}
	return uuid.Must(uuid.NewV7())
}

func (s *AuthService) phone(raw string) (domain.Phone, error) {
	p, err := domain.NormalizePhone(raw, s.Cfg.AllowedCountries)
	switch {
	case errors.Is(err, domain.ErrCountryNotSupported):
		return p, ErrCountryNotSupported
	case err != nil:
		return p, ErrInvalidPhone
	}
	return p, nil
}

// OTPSent is returned by RequestOTP.
type OTPSent struct {
	ExpiresIn   time.Duration
	ResendAfter time.Duration
}

// RequestOTP rate-limits by phone and IP, stores a hashed code and sends it.
// The answer is identical for known and unknown numbers.
func (s *AuthService) RequestOTP(ctx context.Context, rawPhone, clientIP, deviceID string) (OTPSent, error) {
	ctx, span := otelx.Tracer("identity/app").Start(ctx, "auth.RequestOTP")
	defer span.End()

	p, err := s.phone(rawPhone)
	if err != nil {
		otpRequests.WithLabelValues("invalid_phone").Inc()
		return OTPSent{}, err
	}
	if len(deviceID) > 128 {
		return OTPSent{}, apperr.Validation("invalid device id", map[string]any{"field": "device_id"})
	}
	if err := s.checkLocked(ctx, p.E164, deviceID); err != nil {
		otpRequests.WithLabelValues("locked").Inc()
		return OTPSent{}, err
	}
	checks := []struct {
		subject string
		limits  []ratelimit.Limit
	}{{"phone:" + p.E164, s.Cfg.OTPLimits}, {"ip:" + clientIP, s.Cfg.OTPLimits}}
	if deviceID != "" {
		checks = append(checks, struct {
			subject string
			limits  []ratelimit.Limit
		}{"device:" + deviceID, s.Cfg.DeviceOTPLimits})
	}
	for _, c := range checks {
		if err := s.limit(ctx, c.subject, c.limits); err != nil {
			otpRequests.WithLabelValues("rate_limited").Inc()
			return OTPSent{}, err
		}
	}

	code, err := domain.GenerateOTP(s.Cfg.OTPLength)
	if err != nil {
		return OTPSent{}, apperr.Internal(err)
	}
	if err := s.OTP.Save(ctx, p.E164, domain.HashOTP(s.Cfg.OTPPepper, p.E164, code), s.Cfg.OTPTTL); err != nil {
		return OTPSent{}, apperr.Internal(fmt.Errorf("save otp: %w", err))
	}
	if err := s.SMS.Send(ctx, p.E164, otpMessage(code)); err != nil {
		otpRequests.WithLabelValues("sms_failed").Inc()
		return OTPSent{}, apperr.Unavailable("could not send the code, try again").Wrap(err)
	}
	otpRequests.WithLabelValues("sent").Inc()
	s.Log.InfoContext(ctx, "otp sent", "phone", p.E164)
	resend := time.Minute
	if len(s.Cfg.OTPLimits) > 0 {
		resend = s.Cfg.OTPLimits[0].Window
	}
	return OTPSent{ExpiresIn: s.Cfg.OTPTTL, ResendAfter: resend}, nil
}

// otpMessage is the English login-code SMS (contracts/i18n sms.otp.en):
// since the decision of 2026-12 SMS goes only in English, one GSM-7 part.
func otpMessage(code string) string {
	return "Your login code: " + code + ". Do not share it."
}

// VerifyInput is the OTP verification request.
type VerifyInput struct {
	Phone    string
	Code     string
	Device   domain.DeviceInput
	ClientIP string
}

// LoginResult is returned after a successful verification or refresh.
type LoginResult struct {
	User         domain.User
	Access       AccessToken
	RefreshToken string
	IsNewUser    bool
}

// VerifyOTP checks the code and logs the user in, registering them (and
// emitting UserRegistered) on first login.
func (s *AuthService) VerifyOTP(ctx context.Context, in VerifyInput) (LoginResult, error) {
	ctx, span := otelx.Tracer("identity/app").Start(ctx, "auth.VerifyOTP")
	defer span.End()

	p, err := s.phone(in.Phone)
	if err != nil {
		return LoginResult{}, err
	}
	if err := in.Device.Validate(); err != nil {
		return LoginResult{}, apperr.Validation("invalid device", map[string]any{"field": "device"})
	}
	if len(in.Code) != s.Cfg.OTPLength {
		return LoginResult{}, apperr.Validation("invalid code format", map[string]any{"field": "code"})
	}
	// A locked phone or device is refused before the code is even looked at,
	// so a lock cannot be bypassed by guessing right.
	if err := s.checkLocked(ctx, p.E164, in.Device.DeviceID); err != nil {
		otpVerifications.WithLabelValues("locked_out").Inc()
		return LoginResult{}, err
	}
	res, attempts, err := s.OTP.Check(ctx, p.E164, domain.HashOTP(s.Cfg.OTPPepper, p.E164, in.Code), s.Cfg.OTPMaxAttempts)
	if err != nil {
		return LoginResult{}, apperr.Internal(fmt.Errorf("check otp: %w", err))
	}
	switch res {
	case domain.OTPExpired:
		otpVerifications.WithLabelValues("expired").Inc()
		return LoginResult{}, ErrOTPExpired
	case domain.OTPLocked:
		otpVerifications.WithLabelValues("locked").Inc()
		if err := s.countFailure(ctx, p.E164, in.Device.DeviceID); err != nil {
			return LoginResult{}, err
		}
		return LoginResult{}, ErrOTPAttemptsExceeded
	case domain.OTPInvalid:
		otpVerifications.WithLabelValues("invalid").Inc()
		if err := s.countFailure(ctx, p.E164, in.Device.DeviceID); err != nil {
			return LoginResult{}, err
		}
		return LoginResult{}, ErrOTPInvalid.WithDetails(map[string]any{"attempts_left": max(s.Cfg.OTPMaxAttempts-attempts, 0)})
	}
	otpVerifications.WithLabelValues("valid").Inc()

	// Mass account creation: a new account counts against the client IP and
	// the device. Existing users are never affected.
	existing, err := s.Repo.UserByPhone(ctx, p.E164)
	if err != nil {
		return LoginResult{}, apperr.Internal(err)
	}
	if existing == nil {
		if err := s.limitRegistration(ctx, in.ClientIP, in.Device.DeviceID); err != nil {
			return LoginResult{}, err
		}
	}

	var out LoginResult
	var roles []string
	err = s.Repo.Tx(ctx, func(tx TxRepo) error {
		u, err := tx.UserByPhone(ctx, p.E164)
		if err != nil {
			return err
		}
		if u == nil {
			nu := domain.User{ID: s.newID(), Phone: p.E164, Status: domain.UserActive, CountryCode: p.Country, CreatedAt: s.now().UTC()}
			if err := s.register(ctx, tx, nu); err != nil {
				return err
			}
			u, out.IsNewUser = &nu, true
		}
		if u.Blocked() {
			return ErrUserBlocked
		}
		out.User = *u
		dev, err := tx.UpsertDevice(ctx, u.ID, in.Device)
		if err != nil {
			return err
		}
		plain, hash, err := domain.NewRefreshToken()
		if err != nil {
			return err
		}
		sess := domain.Session{ID: s.newID(), UserID: u.ID, DeviceID: dev.ID, ExpiresAt: s.now().Add(s.Cfg.RefreshTTL)}
		if err := tx.CreateSession(ctx, sess, hash); err != nil {
			return err
		}
		if roles, _, err = tx.RolesAndPermissions(ctx, u.ID); err != nil {
			return err
		}
		if out.Access, err = s.Tokens.IssueAccess(*u, sess.ID, roles); err != nil {
			return err
		}
		out.RefreshToken = plain
		return nil
	})
	if err != nil {
		return LoginResult{}, err
	}
	logins.WithLabelValues(strconv.FormatBool(out.IsNewUser)).Inc()
	ctx = reqctx.WithUserID(ctx, out.User.ID.String())
	s.Log.InfoContext(ctx, "user logged in", "new_user", out.IsNewUser, "platform", in.Device.Platform)
	return out, nil
}

// limit counts one hit for subject and returns a 429 when a limit is exceeded.
func (s *AuthService) limit(ctx context.Context, subject string, limits []ratelimit.Limit) error {
	if len(limits) == 0 {
		return nil
	}
	res, err := s.Limiter.Allow(ctx, subject, limits...)
	if err != nil {
		return apperr.Internal(fmt.Errorf("rate limit: %w", err))
	}
	if !res.Allowed {
		secs := int(res.RetryAfter.Round(time.Second).Seconds())
		return apperr.RateLimited("too many code requests").WithDetails(map[string]any{
			"retry_after": max(secs, 1), "limit": res.Limit.Name,
		})
	}
	return nil
}

func lockKeys(phone, deviceID string) []string {
	keys := []string{"phone:" + phone}
	if deviceID != "" {
		keys = append(keys, "device:"+deviceID)
	}
	return keys
}

// checkLocked refuses a phone or device under a temporary lock.
func (s *AuthService) checkLocked(ctx context.Context, phone, deviceID string) error {
	if s.Locks == nil {
		return nil
	}
	for _, k := range lockKeys(phone, deviceID) {
		left, err := s.Locks.LockedFor(ctx, k)
		if err != nil {
			return apperr.Internal(fmt.Errorf("lock check: %w", err))
		}
		if left > 0 {
			abuseBlocks.WithLabelValues("locked").Inc()
			return ErrTemporarilyLocked.WithDetails(map[string]any{"retry_after": max(int(left.Round(time.Second).Seconds()), 1)})
		}
	}
	return nil
}

// countFailure records a wrong code; reaching the threshold locks the phone
// and the device for LockFor.
func (s *AuthService) countFailure(ctx context.Context, phone, deviceID string) error {
	if s.Locks == nil || s.Cfg.LockAfterFailures <= 0 {
		return nil
	}
	lim := ratelimit.Limit{Name: "otp-fail", Max: s.Cfg.LockAfterFailures - 1, Window: s.Cfg.LockWindow}
	for _, k := range lockKeys(phone, deviceID) {
		res, err := s.Limiter.Allow(ctx, k, lim)
		if err != nil {
			return apperr.Internal(fmt.Errorf("failure count: %w", err))
		}
		if res.Allowed {
			continue
		}
		if err := s.Locks.Lock(ctx, k, s.Cfg.LockFor); err != nil {
			return apperr.Internal(fmt.Errorf("lock: %w", err))
		}
		abuseBlocks.WithLabelValues("lock_set").Inc()
		s.Log.WarnContext(ctx, "login temporarily locked after repeated wrong codes", "subject", maskSubject(k), "for", s.Cfg.LockFor.String())
	}
	return nil
}

func maskSubject(k string) string {
	if p, ok := strings.CutPrefix(k, "phone:"); ok {
		return "phone:" + mask.Phone(p)
	}
	return k
}

// limitRegistration caps new accounts per IP and per device.
func (s *AuthService) limitRegistration(ctx context.Context, clientIP, deviceID string) error {
	for _, c := range []struct {
		subject string
		limits  []ratelimit.Limit
	}{{"ip:" + clientIP, s.Cfg.RegistrationIPLimits}, {"device:" + deviceID, s.Cfg.RegistrationDeviceLimits}} {
		if clientIP == "" && strings.HasPrefix(c.subject, "ip:") {
			continue
		}
		if err := s.limit(ctx, "reg:"+c.subject, c.limits); err != nil {
			abuseBlocks.WithLabelValues("registration_limit").Inc()
			return ErrRegistrationLimited.WithDetails(map[string]any{"limit": c.limits[0].Name})
		}
	}
	return nil
}

// register creates the user, default role and profile and enqueues
// UserRegistered — all in the caller's transaction.
func (s *AuthService) register(ctx context.Context, tx TxRepo, u domain.User) error {
	if err := tx.CreateUser(ctx, u); err != nil {
		return err
	}
	if err := tx.AssignRole(ctx, u.ID, domain.DefaultRole); err != nil {
		return err
	}
	prof := domain.DefaultProfile(u.ID, u.CountryCode)
	if err := tx.SaveProfile(ctx, prof); err != nil {
		return err
	}
	env, err := events.New(ctx, producer, "UserRegistered", 1, u.ID.String(), map[string]any{
		"user_id": u.ID, "phone": u.Phone, "country_code": u.CountryCode, "language": prof.Language,
	})
	if err != nil {
		return err
	}
	return tx.Enqueue(ctx, events.RoutingKey("identity", "UserRegistered"), env)
}

// Refresh rotates the refresh token. Presenting an already used token is
// treated as theft: the whole session is revoked.
func (s *AuthService) Refresh(ctx context.Context, plain string) (LoginResult, error) {
	ctx, span := otelx.Tracer("identity/app").Start(ctx, "auth.Refresh")
	defer span.End()
	if plain == "" || len(plain) > 256 {
		return LoginResult{}, ErrInvalidRefreshToken
	}
	var out LoginResult
	var reused *domain.Session
	err := s.Repo.Tx(ctx, func(tx TxRepo) error {
		tok, sess, err := tx.RefreshTokenForUpdate(ctx, domain.HashRefreshToken(plain))
		if err != nil {
			return err
		}
		now := s.now()
		if tok == nil || sess == nil || !sess.Active(now) || now.After(tok.ExpiresAt) {
			return ErrInvalidRefreshToken
		}
		if tok.UsedAt != nil {
			if err := tx.RevokeSession(ctx, sess.ID, "refresh_token_reuse"); err != nil {
				return err
			}
			reused = sess
			return nil // commit the revocation
		}
		u, err := tx.UserByID(ctx, sess.UserID)
		if err != nil {
			return err
		}
		if u == nil || u.Blocked() {
			if err := tx.RevokeSession(ctx, sess.ID, "user_blocked"); err != nil {
				return err
			}
			return ErrUserBlocked
		}
		if err := tx.MarkRefreshUsed(ctx, tok.Hash); err != nil {
			return err
		}
		newPlain, newHash, err := domain.NewRefreshToken()
		if err != nil {
			return err
		}
		if err := tx.RotateRefresh(ctx, sess.ID, newHash, now.Add(s.Cfg.RefreshTTL)); err != nil {
			return err
		}
		roles, _, err := tx.RolesAndPermissions(ctx, u.ID)
		if err != nil {
			return err
		}
		if out.Access, err = s.Tokens.IssueAccess(*u, sess.ID, roles); err != nil {
			return err
		}
		out.User, out.RefreshToken = *u, newPlain
		return nil
	})
	if err != nil {
		return LoginResult{}, err
	}
	if reused != nil {
		if err := s.Revoked.Revoke(ctx, reused.ID.String(), s.Cfg.AccessTTL); err != nil {
			s.Log.ErrorContext(ctx, "cache revocation failed", "error", err)
		}
		s.Log.WarnContext(ctx, "refresh token reuse detected; session revoked", "session_id", reused.ID.String(), "user_id", reused.UserID.String())
		return LoginResult{}, ErrRefreshTokenReused
	}
	return out, nil
}

// Logout revokes the session of the current access token.
func (s *AuthService) Logout(ctx context.Context, sessionID string) error {
	sid, err := uuid.Parse(sessionID)
	if err != nil {
		return apperr.Unauthorized("token has no session")
	}
	if err := s.Repo.RevokeSession(ctx, sid, "logout"); err != nil {
		return err
	}
	if err := s.Revoked.Revoke(ctx, sessionID, s.Cfg.AccessTTL); err != nil {
		return apperr.Internal(err)
	}
	return nil
}

// MaskedPhone is a helper for logs/responses that must not reveal numbers.
func MaskedPhone(p string) string { return mask.Phone(p) }
