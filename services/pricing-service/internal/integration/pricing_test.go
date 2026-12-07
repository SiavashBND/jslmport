//go:build integration

// Package integration runs pricing-service over HTTP against real
// PostgreSQL (testcontainers) and a stub catalog, validating every response
// against contracts/openapi/pricing-service.yaml.
package integration

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/siavashbnd/jslmport/services/pricing-service/internal/adapters/catalogclient"
	httpadapter "github.com/siavashbnd/jslmport/services/pricing-service/internal/adapters/http"
	"github.com/siavashbnd/jslmport/services/pricing-service/internal/adapters/postgres"
	"github.com/siavashbnd/jslmport/services/pricing-service/internal/app"
	"github.com/siavashbnd/jslmport/services/pricing-service/migrations"
	"github.com/siavashbnd/jslmport/shared/go/auth"
	"github.com/siavashbnd/jslmport/shared/go/contracttest"
	"github.com/siavashbnd/jslmport/shared/go/httpclient"
	"github.com/siavashbnd/jslmport/shared/go/migrator"
	"github.com/siavashbnd/jslmport/shared/go/retry"
	"github.com/siavashbnd/jslmport/shared/go/server"
	"github.com/siavashbnd/jslmport/shared/go/testinfra"
)

var (
	roshan100 = uuid.MustParse("11111111-1111-4111-8111-111111111111")
	draftProd = uuid.MustParse("22222222-2222-4222-8222-222222222222")
)

type env struct {
	t        *testing.T
	srv      *httptest.Server
	catalog  *httptest.Server
	pool     *pgxpool.Pool
	key      *rsa.PrivateKey
	clock    *atomic.Int64 // unix nanos added to real time
	contract *contracttest.Contract
}

// stubCatalog serves catalog's public product endpoint (catalog contract shape).
func stubCatalog() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/catalog/products/" + roshan100.String():
			_, _ = w.Write([]byte(`{"id":"` + roshan100.String() + `","code":"ROSHAN-AIRTIME-100","type":"airtime",
				"operator_code":"ROSHAN","name_fa":"شارژ ۱۰۰ افغانی","name_prs":"کریدت ۱۰۰ افغانی","name_en":"100 AFN airtime",
				"face_value":{"amount":10000,"currency":"AFN"},"data_mb":null,"validity_days":null,"status":"published"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":"NOT_FOUND","message":"product not found"}}`))
		}
	}))
}

func setup(t *testing.T) *env {
	t.Helper()
	dsn := testinfra.PostgresDSN(t)
	for _, step := range []func() error{
		func() error { return migrator.Up(migrations.FS, dsn) },
		func() error { return migrator.Down(migrations.FS, dsn, 1) },
		func() error { return migrator.Up(migrations.FS, dsn) },
	} {
		if err := step(); err != nil {
			t.Fatal(err)
		}
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	cat := stubCatalog()
	t.Cleanup(cat.Close)

	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	clock := &atomic.Int64{}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := &httpadapter.Handler{
		Svc: &app.Service{
			Cfg:  app.Config{PayCurrencies: []string{"IRR"}, RoundUpTo: map[string]int64{"IRR": 1000}, QuoteTTL: 10 * time.Minute},
			Repo: postgres.New(pool),
			Catalog: &catalogclient.Client{BaseURL: cat.URL, HTTP: httpclient.New(httpclient.Options{
				Timeout: time.Second, Retry: retry.Policy{MaxRetries: 0, BaseDelay: time.Millisecond, MaxDelay: time.Millisecond},
			})},
			Log: log,
			Now: func() time.Time { return time.Now().Add(time.Duration(clock.Load())) },
		},
		Verifier: &auth.Verifier{Keys: auth.StaticKeySet{"k1": &key.PublicKey}, Issuer: "iss", Audience: "aud"},
	}
	router := server.NewRouter(log, nil)
	h.Routes(router)
	srv := httptest.NewServer(router)
	t.Cleanup(srv.Close)
	return &env{t: t, srv: srv, catalog: cat, pool: pool, key: key, clock: clock, contract: contracttest.Load(t, "pricing-service.yaml")}
}

func (e *env) token(sub, typ string, scopes ...string) string {
	now := time.Now()
	c := auth.Claims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer: "iss", Subject: sub, Audience: jwt.ClaimStrings{"aud"},
			IssuedAt: jwt.NewNumericDate(now), ExpiresAt: jwt.NewNumericDate(now.Add(time.Hour)),
		},
		Type: typ, Scope: scopes,
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, c)
	tok.Header["kid"] = "k1"
	s, _ := tok.SignedString(e.key)
	return s
}

type resp struct {
	code int
	body map[string]any
}

func (r resp) errCode() string {
	m, _ := r.body["error"].(map[string]any)
	s, _ := m["code"].(string)
	return s
}

func (e *env) call(method, path, bearer string, body any) resp {
	e.t.Helper()
	var rdr io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rdr = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, e.srv.URL+path, rdr)
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	out := resp{code: res.StatusCode}
	_ = json.Unmarshal(raw, &out.body)
	e.contract.Check(e.t, req, res, raw)
	return out
}

func amount(m any, path ...string) float64 {
	for _, p := range path {
		m = m.(map[string]any)[p]
	}
	return m.(float64)
}

func (e *env) seedPricing(admin string) {
	now := time.Now().UTC()
	if r := e.call("POST", "/internal/v1/pricing/rates", admin, map[string]any{
		"base": "AFN", "quote": "IRR", "rate": "14000.5", "source": "manual:test",
		"valid_from": now.Add(-time.Hour), "valid_until": now.Add(24 * time.Hour),
	}); r.code != 201 || r.body["rate"] != "14000.50000000" || r.body["created_by"] != "svc:admin" {
		e.t.Fatalf("rate: %d %v", r.code, r.body)
	}
	if r := e.call("POST", "/internal/v1/pricing/rules", admin, map[string]any{
		"scope": "global", "scope_ref": nil, "margin_bps": 500, "priority": 100, "active": true,
		"fixed_fee": map[string]any{"amount": 50000, "currency": "IRR"}, "valid_from": now.Add(-time.Hour),
	}); r.code != 201 {
		e.t.Fatalf("rule: %d %v", r.code, r.body)
	}
}

func TestQuoteFlow(t *testing.T) {
	e := setup(t)
	admin := e.token("svc:admin", auth.TypeService, "pricing:write")
	user := uuid.New()
	userTok := e.token(user.String(), auth.TypeAccess)

	// Rates need a source and a validity window; writes need the right scope.
	if r := e.call("POST", "/internal/v1/pricing/rates", admin, map[string]any{
		"base": "AFN", "quote": "IRR", "rate": "14000", "source": "", "valid_from": time.Now(), "valid_until": time.Now(),
	}); r.code != 400 {
		t.Fatalf("invalid rate: %d", r.code)
	}
	if r := e.call("POST", "/internal/v1/pricing/rates", e.token("svc:x", auth.TypeService, "pricing:read"), map[string]any{}); r.code != 403 {
		t.Fatalf("read scope writing: %d", r.code)
	}

	// No rate yet → FX_RATE_UNAVAILABLE.
	body := map[string]any{"product_id": roshan100, "pay_currency": "IRR"}
	if r := e.call("POST", "/api/v1/pricing/quote", userTok, body); r.code != 422 || r.errCode() != app.CodeFxRateUnavailable {
		t.Fatalf("no rate: %d %v", r.code, r.body)
	}
	e.seedPricing(admin)
	if r := e.call("GET", "/api/v1/pricing/rates", "", nil); r.code != 200 || len(r.body["items"].([]any)) != 1 {
		t.Fatalf("rates: %d %v", r.code, r.body)
	}

	// A quote needs a user token.
	if r := e.call("POST", "/api/v1/pricing/quote", "", body); r.code != 401 {
		t.Fatalf("anonymous quote: %d", r.code)
	}
	r := e.call("POST", "/api/v1/pricing/quote", userTok, body)
	if r.code != 201 {
		t.Fatalf("quote: %d %v", r.code, r.body)
	}
	// 100 AFN × 14000.5 = 1,400,050; +5% = 70,003; +50,000 fee = 1,520,053 → 1,521,000 IRR.
	if amount(r.body, "pay_amount", "amount") != 1521000 || amount(r.body, "breakdown", "rounding", "amount") != 947 ||
		r.body["product"].(map[string]any)["code"] != "ROSHAN-AIRTIME-100" || r.body["user_id"] != user.String() {
		t.Fatalf("quote body: %v", r.body)
	}
	quoteID := r.body["id"].(string)

	// An operator rule is more specific than the global one.
	now := time.Now().UTC()
	if r := e.call("POST", "/internal/v1/pricing/rules", admin, map[string]any{
		"scope": "operator", "scope_ref": "ROSHAN", "margin_bps": 300, "priority": 10, "active": true, "valid_from": now.Add(-time.Minute),
	}); r.code != 201 {
		t.Fatalf("operator rule: %d %v", r.code, r.body)
	}
	if r := e.call("POST", "/api/v1/pricing/quote", userTok, body); r.code != 201 || amount(r.body, "pay_amount", "amount") != 1443000 {
		t.Fatalf("operator-rule quote: %v", r.body) // 1,400,050 + 42,002 (3%, half up) = 1,442,052 → 1,443,000
	}

	// Unknown product, unsupported pay currency.
	if r := e.call("POST", "/api/v1/pricing/quote", userTok, map[string]any{"product_id": draftProd, "pay_currency": "IRR"}); r.errCode() != app.CodeProductUnavailable {
		t.Fatalf("unknown product: %d %v", r.code, r.body)
	}
	if r := e.call("POST", "/api/v1/pricing/quote", userTok, map[string]any{"product_id": roshan100, "pay_currency": "USD"}); r.errCode() != app.CodePayCurrency {
		t.Fatalf("pay currency: %d %v", r.code, r.body)
	}

	// Consume: order-service scope, idempotent on order id.
	consumer := e.token("svc:order-service", auth.TypeService, "pricing:consume")
	order1, order2 := uuid.New(), uuid.New()
	path := "/internal/v1/pricing/quotes/" + quoteID + "/consume"
	if r := e.call("POST", path, e.token("svc:x", auth.TypeService, "pricing:read"), map[string]any{"order_id": order1, "user_id": user}); r.code != 403 {
		t.Fatalf("read scope consuming: %d", r.code)
	}
	if r := e.call("POST", path, consumer, map[string]any{"order_id": order1, "user_id": uuid.New()}); r.errCode() != app.CodeQuoteUserMismatch {
		t.Fatalf("other user: %d %v", r.code, r.body)
	}
	r = e.call("POST", path, consumer, map[string]any{"order_id": order1, "user_id": user})
	if r.code != 200 || r.body["consumed_by_order_id"] != order1.String() || amount(r.body, "pay_amount", "amount") != 1521000 {
		t.Fatalf("consume: %d %v", r.code, r.body)
	}
	if r := e.call("POST", path, consumer, map[string]any{"order_id": order1, "user_id": user}); r.code != 200 {
		t.Fatalf("replay: %d", r.code)
	}
	if r := e.call("POST", path, consumer, map[string]any{"order_id": order2, "user_id": user}); r.code != 409 || r.errCode() != app.CodeQuoteConsumed {
		t.Fatalf("second order: %d %v", r.code, r.body)
	}

	// Rates recorded later do not change an issued quote (price snapshot).
	if r := e.call("POST", "/internal/v1/pricing/rates", admin, map[string]any{
		"base": "AFN", "quote": "IRR", "rate": "20000", "source": "manual:test",
		"valid_from": now.Add(-time.Minute), "valid_until": now.Add(time.Hour),
	}); r.code != 201 {
		t.Fatal(r.code)
	}
	if r := e.call("GET", "/internal/v1/pricing/quotes/"+quoteID, consumer, nil); amount(r.body, "pay_amount", "amount") != 1521000 || r.body["fx_rate"] != "14000.50000000" {
		t.Fatalf("snapshot changed: %v", r.body)
	}

	// Expiry: after 10 minutes the quote can no longer be used.
	r = e.call("POST", "/api/v1/pricing/quote", userTok, body)
	fresh := r.body["id"].(string)
	e.clock.Store(int64(11 * time.Minute))
	if r := e.call("POST", "/internal/v1/pricing/quotes/"+fresh+"/consume", consumer, map[string]any{"order_id": uuid.New(), "user_id": user}); r.errCode() != app.CodeQuoteExpired {
		t.Fatalf("expired: %d %v", r.code, r.body)
	}
	// ...but a replay of an already-recorded consumption still succeeds.
	if r := e.call("POST", path, consumer, map[string]any{"order_id": order1, "user_id": user}); r.code != 200 {
		t.Fatalf("replay after expiry: %d", r.code)
	}
	e.clock.Store(0)

	// Catalog outage → 503, never a guessed price.
	e.catalog.Close()
	if r := e.call("POST", "/api/v1/pricing/quote", userTok, body); r.code != 503 {
		t.Fatalf("catalog down: %d %v", r.code, r.body)
	}
}

func TestConcurrentConsumeIsSingleUse(t *testing.T) {
	e := setup(t)
	e.seedPricing(e.token("svc:admin", auth.TypeService, "admin"))
	user := uuid.New()
	r := e.call("POST", "/api/v1/pricing/quote", e.token(user.String(), auth.TypeAccess), map[string]any{"product_id": roshan100, "pay_currency": "IRR"})
	path := "/internal/v1/pricing/quotes/" + r.body["id"].(string) + "/consume"
	consumer := e.token("svc:order-service", auth.TypeService, "pricing:consume")

	var ok, conflict atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			switch r := e.call("POST", path, consumer, map[string]any{"order_id": uuid.New(), "user_id": user}); r.code {
			case 200:
				ok.Add(1)
			case 409:
				conflict.Add(1)
			default:
				t.Errorf("unexpected %d %v", r.code, r.body)
			}
		}()
	}
	wg.Wait()
	if ok.Load() != 1 || conflict.Load() != 9 {
		t.Fatalf("ok=%d conflict=%d", ok.Load(), conflict.Load())
	}
}
