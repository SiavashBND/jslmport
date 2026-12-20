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
	"strings"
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
	"github.com/siavashbnd/jslmport/services/pricing-service/internal/domain"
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
			Cfg: app.Config{PayCurrencies: []string{"IRR"}, RoundUpTo: map[string]int64{"IRR": 1000}, QuoteTTL: 10 * time.Minute,
				FX: domain.FxPolicy{AFNSource: "dab", ReferenceSource: "bonbast", AlertBPS: 200,
					MaxInputAge: 24 * time.Hour, MaxValidity: 7 * 24 * time.Hour}},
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
	e.seedPricing(e.token("svc:admin", auth.TypeService, "pricing:write"))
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

func fxInputs(now time.Time, irr, ref string) map[string]any {
	at := now.Add(-time.Hour).UTC().Format(time.RFC3339)
	return map[string]any{
		"afn_per_usd":           map[string]any{"rate": "70", "source": "dab", "observed_at": at},
		"irr_per_usd":           map[string]any{"rate": irr, "source": "exchange-office", "observed_at": at},
		"irr_per_usd_reference": map[string]any{"rate": ref, "source": "Bonbast", "observed_at": at},
		"valid_from":            now.UTC().Format(time.RFC3339),
		"valid_until":           now.Add(48 * time.Hour).UTC().Format(time.RFC3339),
	}
}

// Manual rates and margins take two different people (directive 8). The
// AFN rate comes from Da Afghanistan Bank, the toman rate is compared with
// Bonbast and a difference above 2% is flagged. The panel's scope cannot
// write rates or rules directly.
func TestManualChangesTakeTwoPeople(t *testing.T) {
	e := setup(t)
	panel := e.token("svc:admin-service", auth.TypeService, "admin")
	now := time.Now()
	// Direct writes are closed to the panel.
	if r := e.call("POST", "/internal/v1/pricing/rates", panel, map[string]any{}); r.code != 403 {
		t.Fatalf("panel wrote a rate directly: %d", r.code)
	}
	if r := e.call("POST", "/internal/v1/pricing/rules", panel, map[string]any{}); r.code != 403 {
		t.Fatalf("panel wrote a rule directly: %d", r.code)
	}
	if r := e.call("POST", "/internal/v1/pricing/changes", e.token("svc:x", auth.TypeService, "pricing:write"), map[string]any{}); r.code != 403 {
		t.Fatalf("change without admin scope: %d", r.code)
	}
	req := func(body map[string]any) resp {
		return e.call("POST", "/internal/v1/pricing/changes", panel, body)
	}
	// Bad inputs: wrong AFN source, wrong reference, stale reading, system as admin.
	for name, mut := range map[string]func(fx map[string]any){
		"afn source":  func(fx map[string]any) { fx["afn_per_usd"].(map[string]any)["source"] = "bonbast" },
		"ref source":  func(fx map[string]any) { fx["irr_per_usd_reference"].(map[string]any)["source"] = "xe" },
		"same source": func(fx map[string]any) { fx["irr_per_usd"].(map[string]any)["source"] = "bonbast" },
		"stale": func(fx map[string]any) {
			fx["irr_per_usd"].(map[string]any)["observed_at"] = now.Add(-25 * time.Hour).Format(time.RFC3339)
		},
		"zero rate":    func(fx map[string]any) { fx["afn_per_usd"].(map[string]any)["rate"] = "0" },
		"long window":  func(fx map[string]any) { fx["valid_until"] = now.Add(30 * 24 * time.Hour).Format(time.RFC3339) },
		"no reference": func(fx map[string]any) { delete(fx, "irr_per_usd_reference") },
	} {
		fx := fxInputs(now, "1020000", "1030000")
		mut(fx)
		if r := req(map[string]any{"kind": "fx_rate", "admin_id": "fin-1", "reason": "weekly rate", "fx_rate": fx}); r.code != 400 {
			t.Errorf("%s: %d %v", name, r.code, r.body)
		}
	}
	if r := req(map[string]any{"kind": "fx_rate", "admin_id": "System", "reason": "weekly rate", "fx_rate": fxInputs(now, "1", "1")}); r.code != 400 {
		t.Fatalf("system as admin: %d", r.code)
	}

	// Within 2%: not flagged. 1,020,000 / 70 = 14571.42857143 IRR per AFN.
	r := req(map[string]any{"kind": "fx_rate", "admin_id": "fin-1", "reason": "weekly rate", "fx_rate": fxInputs(now, "1020000", "1030000")})
	if r.code != 202 || r.body["flagged"] != false || r.body["status"] != "pending" {
		t.Fatalf("request: %d %v", r.code, r.body)
	}
	res := r.body["result"].(map[string]any)
	if res["rate"] != "14571.42857143" || res["deviation_bps"] != float64(98) {
		t.Fatalf("result: %v", res)
	}
	id := r.body["id"].(string)
	if r := req(map[string]any{"kind": "fx_rate", "admin_id": "fin-2", "reason": "another", "fx_rate": fxInputs(now, "1020000", "1030000")}); r.code != 409 {
		t.Fatalf("second pending rate: %d", r.code)
	}
	if rates := e.call("GET", "/api/v1/pricing/rates", "", nil); len(rates.body["items"].([]any)) != 0 {
		t.Fatal("a rate was applied before approval")
	}
	decide := func(id, verb, who string) resp {
		return e.call("POST", "/internal/v1/pricing/changes/"+id+"/"+verb, panel, map[string]any{"admin_id": who, "reason": "checked both sources"})
	}
	if r := decide(id, "approve", " FIN-1 "); r.code != 403 || r.errCode() != "SAME_ADMIN_NOT_ALLOWED" {
		t.Fatalf("self-approval: %d %v", r.code, r.body)
	}
	r = decide(id, "approve", "fin-2")
	if r.code != 200 || r.body["status"] != "approved" || r.body["applied_id"] == nil {
		t.Fatalf("approve: %d %v", r.code, r.body)
	}
	if r := decide(id, "reject", "fin-3"); r.code != 409 {
		t.Fatalf("decided twice: %d", r.code)
	}
	rates := e.call("GET", "/api/v1/pricing/rates", "", nil).body["items"].([]any)
	if len(rates) != 1 {
		t.Fatalf("rates: %v", rates)
	}
	rate := rates[0].(map[string]any)
	if rate["rate"] != "14571.42857143" || rate["base"] != "AFN" || rate["quote"] != "IRR" || rate["created_by"] != "fin-1 (approved by fin-2)" ||
		!strings.Contains(rate["source"].(string), "dab") || !strings.Contains(rate["source"].(string), "Bonbast") {
		t.Fatalf("applied rate: %v", rate)
	}

	// Above 2%: flagged, still decidable by a second person; rejected here.
	r = req(map[string]any{"kind": "fx_rate", "admin_id": "fin-1", "reason": "market moved", "fx_rate": fxInputs(now, "1100000", "1030000")})
	if r.code != 202 || r.body["flagged"] != true || r.body["result"].(map[string]any)["deviation_bps"] != float64(680) {
		t.Fatalf("flagged: %d %v", r.code, r.body)
	}
	if r := decide(r.body["id"].(string), "reject", "fin-2"); r.code != 200 || r.body["status"] != "rejected" || r.body["applied_id"] != nil {
		t.Fatalf("reject: %d %v", r.code, r.body)
	}

	// Inputs that went stale while waiting cannot be approved.
	r = req(map[string]any{"kind": "fx_rate", "admin_id": "fin-1", "reason": "late", "fx_rate": fxInputs(now, "1020000", "1030000")})
	e.clock.Store(int64(24 * time.Hour))
	if r := decide(r.body["id"].(string), "approve", "fin-2"); r.code != 422 || r.errCode() != "CHANGE_INPUTS_STALE" {
		t.Fatalf("stale approve: %d %v", r.code, r.body)
	}
	e.clock.Store(0)

	// Margin change: two people too.
	rule := map[string]any{"scope": "global", "scope_ref": nil, "margin_bps": 700, "priority": 200, "active": true,
		"valid_from": now.UTC().Format(time.RFC3339), "valid_until": nil}
	r = req(map[string]any{"kind": "pricing_rule", "admin_id": "fin-1", "reason": "new margin", "rule": rule})
	if r.code != 202 {
		t.Fatalf("rule request: %d %v", r.code, r.body)
	}
	if rs := e.call("GET", "/internal/v1/pricing/rules", panel, nil).body["items"].([]any); len(rs) != 0 {
		t.Fatal("rule applied before approval")
	}
	if r := decide(r.body["id"].(string), "approve", "fin-2"); r.code != 200 {
		t.Fatalf("rule approve: %d %v", r.code, r.body)
	}
	rs := e.call("GET", "/internal/v1/pricing/rules", panel, nil).body["items"].([]any)
	if len(rs) != 1 || rs[0].(map[string]any)["margin_bps"] != float64(700) {
		t.Fatalf("rules: %v", rs)
	}
	if r := req(map[string]any{"kind": "pricing_rule", "admin_id": "fin-1", "reason": "x", "rule": rule}); r.code != 400 {
		t.Fatalf("short reason: %d", r.code)
	}
	if r := req(map[string]any{"kind": "fx_rate", "admin_id": "fin-1", "reason": "mixed", "rule": rule}); r.code != 400 {
		t.Fatalf("kind/body mismatch: %d", r.code)
	}

	// Lists, and the record is final.
	l := e.call("GET", "/internal/v1/pricing/changes?kind=fx_rate", panel, nil)
	if l.code != 200 || len(l.body["items"].([]any)) != 3 {
		t.Fatalf("list: %d %v", l.code, l.body)
	}
	if r := e.call("GET", "/internal/v1/pricing/changes?status=open", panel, nil); r.code != 400 {
		t.Fatalf("bad status: %d", r.code)
	}
	if r := e.call("GET", "/internal/v1/pricing/changes/"+id, panel, nil); r.code != 200 || r.body["decided_by"] != "fin-2" {
		t.Fatalf("get: %d %v", r.code, r.body)
	}
	ctx := context.Background()
	if _, err := e.pool.Exec(ctx, `UPDATE change_requests SET status = 'rejected' WHERE id = $1`, id); err == nil {
		t.Fatal("a decided request was changed")
	}
	if _, err := e.pool.Exec(ctx, `DELETE FROM change_requests WHERE id = $1`, id); err == nil {
		t.Fatal("a request was deleted")
	}
	if _, err := e.pool.Exec(ctx, `UPDATE fx_rates SET rate = 1`); err == nil {
		t.Fatal("a rate was changed")
	}
	if _, err := e.pool.Exec(ctx, `INSERT INTO change_requests (id, kind, payload, result, requested_by, reason, status, decided_by, decided_at, applied_id, created_at)
		VALUES (gen_random_uuid(), 'pricing_rule', '{}', '{}', 'a', 'abc', 'approved', 'A', now(), gen_random_uuid(), now())`); err == nil {
		t.Fatal("database allowed the requester to approve")
	}
}
