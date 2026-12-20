//go:build integration

// Package integration runs identity-service end to end over HTTP against real
// PostgreSQL and Redis (testcontainers) and validates every response against
// contracts/openapi/identity-service.yaml.
package integration

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pb33f/libopenapi"
	validator "github.com/pb33f/libopenapi-validator"
	"github.com/pb33f/libopenapi/datamodel"
	"github.com/redis/go-redis/v9"

	httpadapter "github.com/siavashbnd/jslmport/services/identity-service/internal/adapters/http"
	"github.com/siavashbnd/jslmport/services/identity-service/internal/adapters/postgres"
	"github.com/siavashbnd/jslmport/services/identity-service/internal/adapters/redisstore"
	"github.com/siavashbnd/jslmport/services/identity-service/internal/adapters/sms"
	"github.com/siavashbnd/jslmport/services/identity-service/internal/adapters/svcclients"
	"github.com/siavashbnd/jslmport/services/identity-service/internal/adapters/token"
	"github.com/siavashbnd/jslmport/services/identity-service/internal/app"
	"github.com/siavashbnd/jslmport/services/identity-service/migrations"
	"github.com/siavashbnd/jslmport/shared/go/auth"
	"github.com/siavashbnd/jslmport/shared/go/migrator"
	"github.com/siavashbnd/jslmport/shared/go/ratelimit"
	"github.com/siavashbnd/jslmport/shared/go/server"
	"github.com/siavashbnd/jslmport/shared/go/testinfra"
)

type env struct {
	ip       string // X-Real-IP; default 203.0.113.7
	t        *testing.T
	srv      *httptest.Server
	pool     *pgxpool.Pool
	rdb      *redis.Client
	sms      *sms.Mock
	check    validator.Validator
	verifier *auth.Verifier
}

func setup(t *testing.T) *env {
	t.Helper()
	ctx := context.Background()
	dsn := testinfra.PostgresDSN(t)
	if err := migrator.Up(migrations.FS, dsn); err != nil {
		t.Fatal(err)
	}
	// Down and up again: migrations must be reversible.
	if err := migrator.Down(migrations.FS, dsn, 2); err != nil {
		t.Fatal(err)
	}
	if err := migrator.Up(migrations.FS, dsn); err != nil {
		t.Fatal(err)
	}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	rdb := redis.NewClient(&redis.Options{Addr: testinfra.Redis(t)})

	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	signer, _ := token.NewSigner(key, "iss", "aud", 15*time.Minute)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	repo := postgres.New(pool)
	mock := &sms.Mock{Client: rdb, Log: log}
	authSvc := &app.AuthService{
		Cfg: app.AuthConfig{
			AllowedCountries: []string{"IR", "AF"}, OTPLength: 6, OTPTTL: 2 * time.Minute, OTPMaxAttempts: 5,
			OTPPepper: []byte("integration-pepper-123"), OTPLimits: app.DefaultOTPLimits(),
			AccessTTL: 15 * time.Minute, RefreshTTL: 30 * 24 * time.Hour,
		},
		Repo: repo, OTP: redisstore.OTPStore{Client: rdb}, Limiter: &ratelimit.Limiter{Client: rdb},
		SMS: mock, Tokens: signer, Revoked: redisstore.Revocations{Client: rdb}, Log: log,
	}
	h := &httpadapter.Handler{
		Auth: authSvc, Users: &app.UserService{Repo: repo},
		Verifier: &auth.Verifier{Keys: signer.KeySet(), Issuer: "iss", Audience: "aud"},
		JWKS:     signer.JWKS, DevSMS: mock,
	}
	reg, err := svcclients.Parse([]byte(`{"clients":[{"id":"order-service","secret_sha256":"` +
		svcclients.HashSecret(testClientSecret) + `","scopes":["pricing:consume","pricing:read"]},` +
		`{"id":"notification-service","secret_sha256":"` + svcclients.HashSecret(testClientSecret) + `","scopes":["users:contact"]},` +
		`{"id":"admin-service","secret_sha256":"` + svcclients.HashSecret(testClientSecret) + `","scopes":["admin"]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	h.ServiceClients, h.ServiceTokens, h.ServiceTokenTTL = reg, signer, 5*time.Minute
	router := server.NewRouter(log, nil)
	h.Routes(router)
	srv := httptest.NewServer(router)
	t.Cleanup(srv.Close)

	return &env{t: t, verifier: h.Verifier, srv: srv, pool: pool, rdb: rdb, sms: mock, check: contractValidator(t)}
}

func contractValidator(t *testing.T) validator.Validator {
	t.Helper()
	dir, _ := filepath.Abs("../../../../contracts/openapi")
	spec, err := os.ReadFile(filepath.Join(dir, "identity-service.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	doc, err := libopenapi.NewDocumentWithConfiguration(spec, &datamodel.DocumentConfiguration{
		BasePath: dir, AllowFileReferences: true, ExtractRefsSequentially: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	v, errs := validator.NewValidator(doc)
	if len(errs) > 0 {
		t.Fatalf("validator: %v", errs)
	}
	return v
}

type resp struct {
	code int
	body map[string]any
	hdr  http.Header
}

// call performs a request through the real HTTP stack and, for documented
// endpoints, validates the response against the OpenAPI contract.
func (e *env) call(method, path, bearer string, body any) resp {
	e.t.Helper()
	var rdr io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rdr = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, e.srv.URL+path, rdr)
	req.Header.Set("Content-Type", "application/json")
	ip := "203.0.113.7"
	if e.ip != "" {
		ip = e.ip
	}
	req.Header.Set("X-Real-IP", ip)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	out := resp{code: res.StatusCode, hdr: res.Header}
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &out.body)
	}
	if !strings.HasPrefix(path, "/internal/v1/dev/") {
		cr, _ := http.NewRequest(method, "http://localhost:8080"+path, nil)
		cr.Header = req.Header
		res.Body = io.NopCloser(bytes.NewReader(raw))
		if ok, errs := e.check.ValidateHttpResponse(cr, res); !ok {
			for _, ve := range errs {
				e.t.Errorf("contract violation %s %s -> %d: %s %s", method, path, res.StatusCode, ve.Message, ve.Reason)
				for _, se := range ve.SchemaValidationErrors {
					e.t.Errorf("   %s: %s", se.FieldPath, se.Reason)
				}
			}
		}
	}
	return out
}

func (e *env) lastCode(phone string) string {
	e.t.Helper()
	msg, err := e.sms.Last(context.Background(), phone)
	if err != nil || msg == nil {
		e.t.Fatalf("no sms for %s: %v", phone, err)
	}
	for i := 0; i+6 <= len(msg.Text); i++ {
		if c := msg.Text[i : i+6]; strings.Trim(c, "0123456789") == "" {
			return c
		}
	}
	e.t.Fatal("no code in sms")
	return ""
}

var device = map[string]any{"device_id": "it-device", "name": "CI", "platform": "android"}

func TestIdentityFlow(t *testing.T) {
	e := setup(t)
	phone := "+989121234567"

	r := e.call("POST", "/api/v1/auth/otp/request", "", map[string]any{"phone": "0912 123 4567"})
	if r.code != 202 || r.body["expires_in"].(float64) != 120 {
		t.Fatalf("otp request: %d %v", r.code, r.body)
	}
	// Stored only as a hash.
	if h, _ := e.rdb.HGet(context.Background(), "otp:"+phone, "h").Result(); len(h) != 64 || strings.Contains(h, e.lastCode(phone)) {
		t.Fatalf("otp not hashed: %q", h)
	}
	if r := e.call("POST", "/api/v1/auth/otp/request", "", map[string]any{"phone": phone}); r.code != 429 || r.hdr.Get("Retry-After") == "" {
		t.Fatalf("resend not limited: %d", r.code)
	}

	if r := e.call("POST", "/api/v1/auth/otp/verify", "", map[string]any{"phone": phone, "code": "000000", "device": device}); r.code != 422 {
		t.Fatalf("wrong code: %d %v", r.code, r.body)
	}
	r = e.call("POST", "/api/v1/auth/otp/verify", "", map[string]any{"phone": phone, "code": e.lastCode(phone), "device": device})
	if r.code != 200 || r.body["is_new_user"] != true || r.hdr.Get("Cache-Control") != "no-store" {
		t.Fatalf("verify: %d %v", r.code, r.body)
	}
	access, refresh := r.body["access_token"].(string), r.body["refresh_token"].(string)
	userID := r.body["user"].(map[string]any)["id"].(string)

	// UserRegistered is in the outbox (same transaction as the user row).
	var n int
	_ = e.pool.QueryRow(context.Background(), `SELECT count(*) FROM outbox WHERE event_type='UserRegistered' AND aggregate_id=$1`, userID).Scan(&n)
	if n != 1 {
		t.Fatalf("outbox rows: %d", n)
	}

	if r := e.call("GET", "/api/v1/users/me", access, nil); r.code != 200 || r.body["phone"] != phone {
		t.Fatalf("me: %d %v", r.code, r.body)
	}
	if r := e.call("GET", "/api/v1/users/me", "", nil); r.code != 401 {
		t.Fatalf("me without token: %d", r.code)
	}
	r = e.call("GET", "/api/v1/users/me/permissions", access, nil)
	if r.code != 200 || len(r.body["permissions"].([]any)) != 5 {
		t.Fatalf("permissions: %v", r.body)
	}
	if r := e.call("GET", "/api/v1/profiles/me", access, nil); r.code != 200 || r.body["language"] != "fa" {
		t.Fatalf("profile: %v", r.body)
	}
	if r := e.call("PUT", "/api/v1/profiles/me", access, map[string]any{"full_name": "سیاوش", "language": "prs", "notification_prefs": map[string]any{"sms": true, "push": false}}); r.code != 200 || r.body["language"] != "prs" {
		t.Fatalf("put profile: %d %v", r.code, r.body)
	}
	if r := e.call("PUT", "/api/v1/profiles/me", access, map[string]any{"language": "de"}); r.code != 400 {
		t.Fatalf("invalid profile: %d", r.code)
	}
	if r := e.call("POST", "/api/v1/profiles/me/addresses", access, map[string]any{"country_code": "AF", "city": "هرات", "line1": "جاده ولایت"}); r.code != 201 {
		t.Fatalf("address: %d %v", r.code, r.body)
	}
	if r := e.call("GET", "/api/v1/profiles/me/addresses", access, nil); r.code != 200 || len(r.body["items"].([]any)) != 1 {
		t.Fatalf("addresses: %v", r.body)
	}
	if r := e.call("GET", "/.well-known/jwks.json", "", nil); r.code != 200 || len(r.body["keys"].([]any)) != 1 {
		t.Fatalf("jwks: %v", r.body)
	}

	// Refresh rotation and theft detection.
	r = e.call("POST", "/api/v1/auth/refresh", "", map[string]any{"refresh_token": refresh})
	if r.code != 200 || r.body["refresh_token"] == refresh {
		t.Fatalf("refresh: %d %v", r.code, r.body)
	}
	access2 := r.body["access_token"].(string)
	if r := e.call("POST", "/api/v1/auth/refresh", "", map[string]any{"refresh_token": refresh}); r.code != 401 || r.body["error"].(map[string]any)["code"] != "REFRESH_TOKEN_REUSED" {
		t.Fatalf("reuse: %d %v", r.code, r.body)
	}
	if r := e.call("GET", "/api/v1/users/me", access2, nil); r.code != 401 {
		t.Fatalf("access token of revoked session still valid: %d", r.code)
	}

	// Fresh login, then logout revokes it.
	_ = e.rdb.FlushDB(context.Background()) // reset rate limits
	e.call("POST", "/api/v1/auth/otp/request", "", map[string]any{"phone": phone})
	r = e.call("POST", "/api/v1/auth/otp/verify", "", map[string]any{"phone": phone, "code": e.lastCode(phone), "device": device})
	if r.code != 200 || r.body["is_new_user"] != false {
		t.Fatalf("second login: %v", r.body)
	}
	access3, refresh3 := r.body["access_token"].(string), r.body["refresh_token"].(string)
	if r := e.call("POST", "/api/v1/auth/logout", access3, nil); r.code != 204 {
		t.Fatalf("logout: %d", r.code)
	}
	if r := e.call("GET", "/api/v1/users/me", access3, nil); r.code != 401 {
		t.Fatal("token valid after logout")
	}
	if r := e.call("POST", "/api/v1/auth/refresh", "", map[string]any{"refresh_token": refresh3}); r.code != 401 {
		t.Fatal("refresh valid after logout")
	}
}

const testClientSecret = "test-client-secret-0123456789abcdef0123"

func TestServiceTokenClientCredentials(t *testing.T) {
	e := setup(t)
	if r := e.call("POST", "/internal/v1/auth/token", "", map[string]any{"client_id": "order-service", "client_secret": "wrong-secret-wrong-secret-wrong-secret"}); r.code != 401 {
		t.Fatalf("wrong secret: %d", r.code)
	}
	if r := e.call("POST", "/internal/v1/auth/token", "", map[string]any{"client_id": "order-service", "client_secret": testClientSecret, "scope": []string{"admin"}}); r.code != 401 {
		t.Fatalf("scope escalation: %d", r.code)
	}
	r := e.call("POST", "/internal/v1/auth/token", "", map[string]any{"client_id": "order-service", "client_secret": testClientSecret, "scope": []string{"pricing:consume"}})
	if r.code != 200 {
		t.Fatalf("token: %d %v", r.code, r.body)
	}
	c, err := e.verifier.Verify(context.Background(), r.body["access_token"].(string))
	if err != nil {
		t.Fatal(err)
	}
	if c.Type != auth.TypeService || c.Subject != "svc:order-service" || len(c.Scope) != 1 || c.Scope[0] != "pricing:consume" {
		t.Fatalf("claims: %+v", c)
	}
	if r.hdr.Get("Cache-Control") != "no-store" {
		t.Fatal("token response must not be cached")
	}
}

// The phone number behind a user id is given to notification-service only.
func TestUserContactForNotificationsOnly(t *testing.T) {
	e := setup(t)
	phone := "+989129876543"
	e.call("POST", "/api/v1/auth/otp/request", "", map[string]any{"phone": phone})
	r := e.call("POST", "/api/v1/auth/otp/verify", "", map[string]any{"phone": phone, "code": e.lastCode(phone), "device": device})
	if r.code != 200 {
		t.Fatalf("verify: %d %v", r.code, r.body)
	}
	access := r.body["access_token"].(string)
	id := r.body["user"].(map[string]any)["id"].(string)
	e.call("PUT", "/api/v1/profiles/me", access, map[string]any{"language": "ps", "notification_prefs": map[string]any{"sms": false, "push": true}})

	token := func(client, scope string) string {
		r := e.call("POST", "/internal/v1/auth/token", "", map[string]any{"client_id": client, "client_secret": testClientSecret, "scope": []string{scope}})
		if r.code != 200 {
			t.Fatalf("token %s: %d", client, r.code)
		}
		return r.body["access_token"].(string)
	}
	notif := token("notification-service", "users:contact")
	r = e.call("GET", "/internal/v1/users/"+id+"/contact", notif, nil)
	if r.code != 200 || r.body["phone"] != phone || r.body["language"] != "ps" || r.body["sms_enabled"] != false ||
		r.body["status"] != "active" || r.hdr.Get("Cache-Control") != "no-store" {
		t.Fatalf("contact: %d %v", r.code, r.body)
	}
	// Attacks: another service, the user's own token, no token, a made-up id.
	if r := e.call("GET", "/internal/v1/users/"+id+"/contact", token("order-service", "pricing:read"), nil); r.code != 403 {
		t.Errorf("order-service read a phone number: %d", r.code)
	}
	if r := e.call("GET", "/internal/v1/users/"+id+"/contact", access, nil); r.code != 401 && r.code != 403 {
		t.Errorf("user token read the contact endpoint: %d", r.code)
	}
	if r := e.call("GET", "/internal/v1/users/"+id+"/contact", "", nil); r.code != 401 {
		t.Errorf("no token: %d", r.code)
	}
	if r := e.call("GET", "/internal/v1/users/00000000-0000-7000-8000-000000000000/contact", notif, nil); r.code != 404 {
		t.Errorf("unknown user: %d", r.code)
	}
	// order-service cannot even ask identity for the scope.
	if r := e.call("POST", "/internal/v1/auth/token", "", map[string]any{"client_id": "order-service", "client_secret": testClientSecret, "scope": []string{"users:contact"}}); r.code != 401 {
		t.Errorf("order-service obtained users:contact: %d", r.code)
	}
}

// The admin panel may list and look up users (read only); nobody else may.
func TestAdminUserViews(t *testing.T) {
	e := setup(t)
	var ids []string
	for i, phone := range []string{"+989121110001", "+989121110002", "+93791110003"} {
		e.ip = fmt.Sprintf("198.51.100.%d", i+1)
		e.call("POST", "/api/v1/auth/otp/request", "", map[string]any{"phone": phone})
		r := e.call("POST", "/api/v1/auth/otp/verify", "", map[string]any{"phone": phone, "code": e.lastCode(phone), "device": device})
		ids = append(ids, r.body["user"].(map[string]any)["id"].(string))
	}
	e.ip = ""
	tok := e.call("POST", "/internal/v1/auth/token", "", map[string]any{"client_id": "admin-service", "client_secret": testClientSecret, "scope": []string{"admin"}})
	if tok.code != 200 {
		t.Fatalf("admin token: %d", tok.code)
	}
	admin := tok.body["access_token"].(string)
	r := e.call("GET", "/internal/v1/users?limit=2", admin, nil)
	items := r.body["items"].([]any)
	if r.code != 200 || len(items) != 2 || items[0].(map[string]any)["id"] != ids[2] || r.body["next_cursor"] == nil ||
		r.hdr.Get("Cache-Control") != "no-store" {
		t.Fatalf("page 1: %d %v", r.code, r.body)
	}
	r = e.call("GET", "/internal/v1/users?limit=2&cursor="+url.QueryEscape(r.body["next_cursor"].(string)), admin, nil)
	if items := r.body["items"].([]any); r.code != 200 || len(items) != 1 || items[0].(map[string]any)["id"] != ids[0] || r.body["next_cursor"] != nil {
		t.Fatalf("page 2: %d %v", r.code, r.body)
	}
	r = e.call("GET", "/internal/v1/users?phone="+url.QueryEscape("0912 111 0002"), admin, nil)
	if items := r.body["items"].([]any); r.code != 200 || len(items) != 1 || items[0].(map[string]any)["id"] != ids[1] {
		t.Fatalf("by phone: %d %v", r.code, r.body)
	}
	if r := e.call("GET", "/internal/v1/users/"+ids[2], admin, nil); r.code != 200 || r.body["phone"] != "+93791110003" || r.body["language"] == nil {
		t.Fatalf("get: %d %v", r.code, r.body)
	}
	for _, q := range []string{"limit=0", "cursor=x", "phone=123"} {
		if r := e.call("GET", "/internal/v1/users?"+q, admin, nil); r.code != 400 {
			t.Errorf("%s: %d", q, r.code)
		}
	}
	// notification-service may read one contact, not list users.
	notif := e.call("POST", "/internal/v1/auth/token", "", map[string]any{"client_id": "notification-service", "client_secret": testClientSecret, "scope": []string{"users:contact"}}).body["access_token"].(string)
	if r := e.call("GET", "/internal/v1/users", notif, nil); r.code != 403 {
		t.Errorf("notification-service listed users: %d", r.code)
	}
	if r := e.call("GET", "/internal/v1/users/"+ids[0]+"/contact", admin, nil); r.code != 403 {
		t.Errorf("the panel read the contact endpoint: %d", r.code)
	}
	if r := e.call("GET", "/internal/v1/users", "", nil); r.code != 401 {
		t.Errorf("no token: %d", r.code)
	}
}

func TestConcurrentVerifyConsumesCodeOnce(t *testing.T) {
	e := setup(t)
	phone := "+93791234567"
	e.call("POST", "/api/v1/auth/otp/request", "", map[string]any{"phone": phone})
	code := e.lastCode(phone)

	var wg sync.WaitGroup
	results := make(chan int, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			b, _ := json.Marshal(map[string]any{"phone": phone, "code": code, "device": device})
			res, err := http.Post(e.srv.URL+"/api/v1/auth/otp/verify", "application/json", bytes.NewReader(b))
			if err == nil {
				results <- res.StatusCode
				res.Body.Close()
			}
		}()
	}
	wg.Wait()
	close(results)
	ok := 0
	for c := range results {
		if c == 200 {
			ok++
		}
	}
	if ok != 1 {
		t.Fatalf("code accepted %d times", ok)
	}
	var users int
	_ = e.pool.QueryRow(context.Background(), `SELECT count(*) FROM users`).Scan(&users)
	if users != 1 {
		t.Fatalf("users: %d", users)
	}
}
