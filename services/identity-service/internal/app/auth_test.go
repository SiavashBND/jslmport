package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/siavashbnd/jslmport/services/identity-service/internal/domain"
	"github.com/siavashbnd/jslmport/shared/go/apperr"
)

type harness struct {
	svc   *AuthService
	users *UserService
	repo  *fakeRepo
	sms   *fakeSMS
	rev   *fakeRevocations
	clock *time.Time
}

func newHarness() *harness {
	t0 := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	h := &harness{clock: &t0}
	now := func() time.Time { return *h.clock }
	h.repo = newFakeRepo(now)
	h.sms = &fakeSMS{sent: map[string]string{}}
	h.rev = &fakeRevocations{}
	h.svc = &AuthService{
		Cfg: AuthConfig{
			AllowedCountries: []string{"IR", "AF"}, OTPLength: 6, OTPTTL: 2 * time.Minute, OTPMaxAttempts: 5,
			OTPPepper: []byte("pepper"), OTPLimits: DefaultOTPLimits(), AccessTTL: 15 * time.Minute, RefreshTTL: 30 * 24 * time.Hour,
		},
		Repo: h.repo, OTP: &fakeOTP{m: map[string]*otpEntry{}, now: now}, Limiter: &fakeLimiter{hits: map[string][]time.Time{}, now: now},
		SMS: h.sms, Tokens: fakeTokens{}, Revoked: h.rev, Locks: &fakeLocks{m: map[string]time.Time{}, now: now}, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: now,
	}
	h.svc.Cfg.DefaultAbuseConfig()
	h.users = &UserService{Repo: h.repo, Now: now}
	return h
}

func (h *harness) advance(d time.Duration) { *h.clock = h.clock.Add(d) }

var dev = domain.DeviceInput{DeviceID: "dev-1", Name: "Pixel", Platform: "android"}

func code(err error) string {
	var e *apperr.Error
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}

func (h *harness) login(t *testing.T, phone string) LoginResult {
	t.Helper()
	if _, err := h.svc.RequestOTP(context.Background(), phone, "1.1.1.1", ""); err != nil {
		t.Fatal(err)
	}
	p, _ := domain.NormalizePhone(phone, []string{"IR", "AF"})
	res, err := h.svc.VerifyOTP(context.Background(), VerifyInput{Phone: phone, Code: h.sms.code(p.E164), Device: dev})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestRegisterThenLogin(t *testing.T) {
	h := newHarness()
	first := h.login(t, "09121234567")
	if !first.IsNewUser || first.User.Phone != "+989121234567" || first.User.CountryCode != "IR" ||
		first.RefreshToken == "" || !strings.Contains(first.Access.Token, "customer") {
		t.Fatalf("first login: %+v", first)
	}
	if len(h.repo.st.outbox) != 1 || h.repo.st.outbox[0].rk != "identity.user_registered" {
		t.Fatalf("outbox: %+v", h.repo.st.outbox)
	}
	var payload map[string]any
	_ = json.Unmarshal(h.repo.st.outbox[0].env.Payload, &payload)
	if payload["phone"] != "+989121234567" || payload["language"] != "fa" {
		t.Fatalf("payload %v", payload)
	}
	prof, err := h.users.Profile(context.Background(), first.User.ID)
	if err != nil || prof.Language != "fa" {
		t.Fatalf("profile %v %v", prof, err)
	}

	h.advance(2 * time.Minute)
	second := h.login(t, "+989121234567")
	if second.IsNewUser || second.User.ID != first.User.ID || len(h.repo.st.outbox) != 1 {
		t.Fatal("second login must reuse the user and not emit UserRegistered again")
	}
	if len(h.repo.st.sessions) != 2 || len(h.repo.st.devices) != 1 {
		t.Fatalf("sessions=%d devices=%d", len(h.repo.st.sessions), len(h.repo.st.devices))
	}
}

func TestOTPRules(t *testing.T) {
	h := newHarness()
	ctx := context.Background()
	phone := "+989121234567"

	if _, err := h.svc.RequestOTP(ctx, "123", "ip", ""); code(err) != "VALIDATION_ERROR" {
		t.Fatalf("invalid phone: %v", err)
	}
	h.svc.Cfg.AllowedCountries = []string{"IR"}
	if _, err := h.svc.RequestOTP(ctx, "+93791234567", "ip", ""); code(err) != "COUNTRY_NOT_SUPPORTED" {
		t.Fatalf("country: %v", err)
	}
	h.svc.Cfg.AllowedCountries = []string{"IR", "AF"}

	sent, err := h.svc.RequestOTP(ctx, phone, "ip", "")
	if err != nil || sent.ExpiresIn != 2*time.Minute || sent.ResendAfter != time.Minute {
		t.Fatalf("%+v %v", sent, err)
	}
	if strings.Contains(h.sms.sent[phone], "pepper") || h.sms.code(phone) == "" {
		t.Fatal("sms text")
	}
	// Resend within 60s is rate limited (per phone)...
	_, err = h.svc.RequestOTP(ctx, phone, "other-ip", "")
	if code(err) != "RATE_LIMITED" {
		t.Fatalf("resend: %v", err)
	}
	// ...and per IP.
	if _, err := h.svc.RequestOTP(ctx, "+989121111111", "ip", ""); code(err) != "RATE_LIMITED" {
		t.Fatalf("ip limit: %v", err)
	}

	right := h.sms.code(phone)
	wrong := "000000"
	if wrong == right {
		wrong = "111111"
	}
	verify := func(c string) error {
		_, err := h.svc.VerifyOTP(ctx, VerifyInput{Phone: phone, Code: c, Device: dev})
		return err
	}
	if err := verify("12"); code(err) != "VALIDATION_ERROR" {
		t.Fatalf("format: %v", err)
	}
	for i := 1; i <= 4; i++ {
		err := verify(wrong)
		var e *apperr.Error
		if !errors.As(err, &e) || e.Code != "OTP_INVALID" || e.Details["attempts_left"] != 5-i {
			t.Fatalf("attempt %d: %v", i, err)
		}
	}
	if err := verify(wrong); code(err) != "OTP_ATTEMPTS_EXCEEDED" {
		t.Fatalf("5th: %v", err)
	}
	if err := verify(right); code(err) != "OTP_EXPIRED" {
		t.Fatalf("locked code still usable: %v", err)
	}

	// New code after the cooldown; expires after 2 minutes.
	h.advance(61 * time.Second)
	if _, err := h.svc.RequestOTP(ctx, phone, "ip2", ""); err != nil {
		t.Fatal(err)
	}
	h.advance(121 * time.Second)
	if err := verify(h.sms.code(phone)); code(err) != "OTP_EXPIRED" {
		t.Fatalf("expired code accepted: %v", err)
	}

	// Single use.
	h.advance(time.Minute)
	if _, err := h.svc.RequestOTP(ctx, phone, "ip3", ""); err != nil {
		t.Fatal(err)
	}
	c := h.sms.code(phone)
	if err := verify(c); err != nil {
		t.Fatal(err)
	}
	if err := verify(c); code(err) != "OTP_EXPIRED" {
		t.Fatalf("code reused: %v", err)
	}

	// 5 per hour per phone.
	for i := 0; i < 2; i++ {
		h.advance(61 * time.Second)
		if _, err := h.svc.RequestOTP(ctx, phone, uuid.NewString(), ""); err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
	}
	h.advance(61 * time.Second)
	if _, err := h.svc.RequestOTP(ctx, phone, "fresh-ip", ""); code(err) != "RATE_LIMITED" {
		t.Fatalf("6th request within the hour: %v", err)
	}
}

func TestSMSFailure(t *testing.T) {
	h := newHarness()
	h.sms.fail = true
	if _, err := h.svc.RequestOTP(context.Background(), "+989121234567", "ip", ""); code(err) != "SERVICE_UNAVAILABLE" {
		t.Fatalf("got %v", err)
	}
}

func TestBlockedUser(t *testing.T) {
	h := newHarness()
	first := h.login(t, "+989121234567")
	u := h.repo.st.users[first.User.ID]
	u.Status = domain.UserBlocked
	h.repo.st.users[u.ID] = u

	if _, err := h.svc.Refresh(context.Background(), first.RefreshToken); code(err) != "USER_BLOCKED" {
		t.Fatalf("refresh: %v", err)
	}
	h.advance(2 * time.Minute)
	_, _ = h.svc.RequestOTP(context.Background(), "+989121234567", "ip", "")
	_, err := h.svc.VerifyOTP(context.Background(), VerifyInput{Phone: "+989121234567", Code: h.sms.code("+989121234567"), Device: dev})
	if code(err) != "USER_BLOCKED" {
		t.Fatalf("login: %v", err)
	}
}

func TestRefreshRotationAndReuse(t *testing.T) {
	h := newHarness()
	ctx := context.Background()
	login := h.login(t, "+93791234567")

	r1, err := h.svc.Refresh(ctx, login.RefreshToken)
	if err != nil || r1.RefreshToken == login.RefreshToken || r1.User.ID != login.User.ID {
		t.Fatalf("rotate: %v", err)
	}
	r2, err := h.svc.Refresh(ctx, r1.RefreshToken)
	if err != nil {
		t.Fatal(err)
	}
	// Replaying an old token revokes the whole session...
	if _, err := h.svc.Refresh(ctx, login.RefreshToken); code(err) != "REFRESH_TOKEN_REUSED" {
		t.Fatalf("reuse: %v", err)
	}
	// ...so even the latest token stops working, and access tokens are revoked.
	if _, err := h.svc.Refresh(ctx, r2.RefreshToken); code(err) != "INVALID_REFRESH_TOKEN" {
		t.Fatalf("after reuse: %v", err)
	}
	var sid string
	for id := range h.repo.st.sessions {
		sid = id.String()
	}
	if ok, _ := h.rev.IsRevoked(ctx, sid); !ok {
		t.Fatal("session not marked revoked for access tokens")
	}
	if _, err := h.svc.Refresh(ctx, "garbage"); code(err) != "INVALID_REFRESH_TOKEN" {
		t.Fatalf("garbage: %v", err)
	}
}

func TestRefreshExpiryAndLogout(t *testing.T) {
	h := newHarness()
	ctx := context.Background()
	login := h.login(t, "+989121234567")
	h.advance(31 * 24 * time.Hour)
	if _, err := h.svc.Refresh(ctx, login.RefreshToken); code(err) != "INVALID_REFRESH_TOKEN" {
		t.Fatalf("expired: %v", err)
	}

	login = h.login(t, "+989121234567")
	var sid uuid.UUID
	for id, s := range h.repo.st.sessions {
		if s.RevokedAt == nil && s.ExpiresAt.After(*h.clock) {
			sid = id
		}
	}
	if err := h.svc.Logout(ctx, sid.String()); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.Refresh(ctx, login.RefreshToken); code(err) != "INVALID_REFRESH_TOKEN" {
		t.Fatalf("after logout: %v", err)
	}
	if ok, _ := h.rev.IsRevoked(ctx, sid.String()); !ok {
		t.Fatal("logout did not revoke access")
	}
	if err := h.svc.Logout(ctx, "not-a-uuid"); code(err) != "UNAUTHORIZED" {
		t.Fatal(err)
	}
}

func TestProfileAndAddresses(t *testing.T) {
	h := newHarness()
	ctx := context.Background()
	u := h.login(t, "+989121234567").User

	p, err := h.users.UpdateProfile(ctx, domain.Profile{UserID: u.ID, FullName: " علی رضایی ", Language: "en"})
	if err != nil || p.FullName != "علی رضایی" {
		t.Fatalf("%+v %v", p, err)
	}
	if _, err := h.users.UpdateProfile(ctx, domain.Profile{UserID: u.ID, Language: "xx"}); code(err) != "VALIDATION_ERROR" {
		t.Fatal(err)
	}
	for i := 0; i < domain.MaxAddresses; i++ {
		if _, err := h.users.AddAddress(ctx, domain.Address{UserID: u.ID, CountryCode: "AF", City: "کابل", Line1: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := h.users.AddAddress(ctx, domain.Address{UserID: u.ID, CountryCode: "AF", City: "کابل", Line1: "x"}); code(err) != "TOO_MANY_ADDRESSES" {
		t.Fatalf("limit: %v", err)
	}
	list, _ := h.users.Addresses(ctx, u.ID)
	if len(list) != domain.MaxAddresses {
		t.Fatal(len(list))
	}
	roles, perms, _ := h.users.Permissions(ctx, u.ID)
	if len(roles) != 1 || roles[0] != "customer" || len(perms) == 0 {
		t.Fatal(roles, perms)
	}
}

// ---- abuse protection (negative tests) --------------------------------------

func TestAbuseDeviceOTPLimit(t *testing.T) {
	h := newHarness()
	ctx := context.Background()
	if _, err := h.svc.RequestOTP(ctx, "+989121000001", "ip-a", "dev-x"); err != nil {
		t.Fatal(err)
	}
	// Another number, another IP, same device: refused.
	_, err := h.svc.RequestOTP(ctx, "+989121000002", "ip-b", "dev-x")
	if code(err) != "RATE_LIMITED" {
		t.Fatalf("same device within a minute: %v", err)
	}
	// Ten numbers over a day from one device: the eleventh is refused.
	for i := 0; i < 9; i++ {
		h.advance(10 * time.Minute)
		if _, err := h.svc.RequestOTP(ctx, "+98912200000"+string(rune('0'+i)), "ip-"+string(rune('a'+i)), "dev-y"); err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
		if i == 4 {
			h.advance(time.Hour)
		}
	}
	h.advance(10 * time.Minute)
	_, _ = h.svc.RequestOTP(ctx, "+989123000001", "ip-z", "dev-y")
	h.advance(10 * time.Minute)
	if _, err := h.svc.RequestOTP(ctx, "+989123000002", "ip-zz", "dev-y"); code(err) != "RATE_LIMITED" {
		t.Fatalf("daily device limit: %v", err)
	}
}

func TestAbuseLockoutAfterWrongCodes(t *testing.T) {
	h := newHarness()
	ctx := context.Background()
	phone := "+989121234567"
	wrong := func(n int) error {
		var last error
		for i := 0; i < n; i++ {
			_, last = h.svc.VerifyOTP(ctx, VerifyInput{Phone: phone, Code: "000000", Device: dev})
		}
		return last
	}
	if _, err := h.svc.RequestOTP(ctx, phone, "ip", ""); err != nil {
		t.Fatal(err)
	}
	if err := wrong(5); code(err) != "OTP_ATTEMPTS_EXCEEDED" {
		t.Fatalf("5th wrong: %v", err)
	}
	h.advance(2 * time.Minute)
	if _, err := h.svc.RequestOTP(ctx, phone, "ip", ""); err != nil {
		t.Fatal(err)
	}
	if err := wrong(4); code(err) != "OTP_INVALID" {
		t.Fatalf("9th wrong: %v", err)
	}
	// 10th wrong code in an hour: phone and device locked.
	_ = wrong(1)
	p, _ := domain.NormalizePhone(phone, []string{"IR"})
	right := h.sms.code(p.E164)
	if _, err := h.svc.VerifyOTP(ctx, VerifyInput{Phone: phone, Code: right, Device: dev}); code(err) != "LOGIN_TEMPORARILY_LOCKED" {
		t.Fatalf("correct code during lock must be refused: %v", err)
	}
	if _, err := h.svc.RequestOTP(ctx, phone, "other-ip", "other-dev"); code(err) != "LOGIN_TEMPORARILY_LOCKED" {
		t.Fatalf("new code during lock: %v", err)
	}
	// The device is locked too, for any other number.
	if _, err := h.svc.RequestOTP(ctx, "+989129999999", "ip-2", dev.DeviceID); code(err) != "LOGIN_TEMPORARILY_LOCKED" {
		t.Fatalf("device lock: %v", err)
	}
	h.advance(31 * time.Minute)
	h.login(t, phone)
}

func TestAbuseMassRegistration(t *testing.T) {
	h := newHarness()
	ctx := context.Background()
	reg := func(phone, ip string) error {
		if _, err := h.svc.RequestOTP(ctx, phone, ip, ""); err != nil {
			return err
		}
		p, _ := domain.NormalizePhone(phone, []string{"IR"})
		_, err := h.svc.VerifyOTP(ctx, VerifyInput{Phone: phone, Code: h.sms.code(p.E164), Device: dev, ClientIP: ip})
		return err
	}
	if err := reg("+989121000001", "1.1.1.1"); err != nil {
		t.Fatal(err)
	}
	if err := reg("+989121000002", "1.1.1.2"); err != nil {
		t.Fatal(err)
	}
	// Third new account from the same device in a day: refused.
	if err := reg("+989121000003", "1.1.1.3"); code(err) != "REGISTRATION_LIMITED" {
		t.Fatalf("third account on one device: %v", err)
	}
	if h.repo.userCount() != 2 {
		t.Fatalf("users created: %d", h.repo.userCount())
	}
	// An existing user still logs in on that device.
	h.advance(2 * time.Minute)
	if err := reg("+989121000001", "1.1.1.1"); err != nil {
		t.Fatalf("existing user blocked: %v", err)
	}
	// Ten new accounts per IP per day, across devices.
	h2 := newHarness()
	for i := 0; i < 11; i++ {
		d := domain.DeviceInput{DeviceID: "d" + string(rune('a'+i)), Name: "x", Platform: "android"}
		phone := "+98912300000" + string(rune('0'+i%10))
		if i == 10 {
			phone = "+989123000100"
		}
		if _, err := h2.svc.RequestOTP(ctx, phone, "ip-"+string(rune('a'+i)), ""); err != nil {
			t.Fatal(err)
		}
		p, _ := domain.NormalizePhone(phone, []string{"IR"})
		_, err := h2.svc.VerifyOTP(ctx, VerifyInput{Phone: phone, Code: h2.sms.code(p.E164), Device: d, ClientIP: "5.5.5.5"})
		if i < 10 && err != nil {
			t.Fatalf("account %d: %v", i, err)
		}
		if i == 10 && code(err) != "REGISTRATION_LIMITED" {
			t.Fatalf("11th account from one IP: %v", err)
		}
	}
}
