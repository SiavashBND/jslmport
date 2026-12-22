//go:build integration

// Package integration runs payment-service over HTTP against real
// PostgreSQL (testcontainers) with the real mock gateway, validates every
// JSON response against contracts/openapi/payment-service.yaml and every
// emitted event against contracts/events.
package integration

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pb33f/jsonschema/v6"

	"github.com/siavashbnd/jslmport/services/payment-service/internal/adapters/gateway/mockgateway"
	httpadapter "github.com/siavashbnd/jslmport/services/payment-service/internal/adapters/http"
	"github.com/siavashbnd/jslmport/services/payment-service/internal/adapters/postgres"
	"github.com/siavashbnd/jslmport/services/payment-service/internal/app"
	"github.com/siavashbnd/jslmport/services/payment-service/migrations"
	"github.com/siavashbnd/jslmport/shared/go/auth"
	"github.com/siavashbnd/jslmport/shared/go/contracttest"
	"github.com/siavashbnd/jslmport/shared/go/idempotency"
	"github.com/siavashbnd/jslmport/shared/go/migrator"
	"github.com/siavashbnd/jslmport/shared/go/money"
	"github.com/siavashbnd/jslmport/shared/go/server"
	"github.com/siavashbnd/jslmport/shared/go/testinfra"
)

// flaky wraps the mock gateway so tests can make it fail like a real
// gateway that times out.
type flaky struct {
	*mockgateway.Gateway
	failCreate, failVerify, failRefund atomic.Bool
}

var errDown = errors.New("gateway timeout")

func (f *flaky) CreatePayment(ctx context.Context, req app.CreatePaymentReq) (app.CreatePaymentRes, error) {
	if f.failCreate.Load() {
		return app.CreatePaymentRes{}, errDown
	}
	return f.Gateway.CreatePayment(ctx, req)
}

func (f *flaky) Verify(ctx context.Context, authority string, amount money.Money) (app.VerifyRes, error) {
	if f.failVerify.Load() {
		return app.VerifyRes{}, errDown
	}
	return f.Gateway.Verify(ctx, authority, amount)
}

func (f *flaky) Refund(ctx context.Context, req app.RefundReq) (app.RefundRes, error) {
	if f.failRefund.Load() {
		return app.RefundRes{}, errDown
	}
	return f.Gateway.Refund(ctx, req)
}

type env struct {
	t        *testing.T
	srv      *httptest.Server
	pool     *pgxpool.Pool
	key      *rsa.PrivateKey
	clock    *atomic.Int64
	gw       *flaky
	svc      *app.Service
	contract *contracttest.Contract
	schemas  map[string]*jsonschema.Schema
	svcTok   string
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

	clock := &atomic.Int64{}
	now := func() time.Time { return time.Now().Add(time.Duration(clock.Load())) }
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	gw := &flaky{Gateway: &mockgateway.Gateway{DB: pool, Secret: []byte("test-mock-secret"), Now: now}}
	svc := &app.Service{
		Repo: postgres.New(pool), Gateways: map[string]app.Gateway{"mock": gw}, DefaultGateway: "mock",
		Log: log, Now: now,
	}
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	h := &httpadapter.Handler{
		Svc:         svc,
		Verifier:    &auth.Verifier{Keys: auth.StaticKeySet{"k1": &key.PublicKey}, Issuer: "iss", Audience: "aud"},
		Idempotency: idempotency.PostgresStore{DB: pool},
	}
	router := server.NewRouter(log, nil)
	h.Routes(router)
	(&mockgateway.Pages{G: gw.Gateway, Log: log}).Routes(router, "/api/v1/payments/mock-gateway")
	srv := httptest.NewServer(router)
	t.Cleanup(srv.Close)
	gw.PageURL = srv.URL + "/api/v1/payments/mock-gateway"
	svc.CallbackBaseURL = srv.URL + "/api/v1/payments/callbacks"

	e := &env{t: t, srv: srv, pool: pool, key: key, clock: clock, gw: gw, svc: svc,
		contract: contracttest.Load(t, "payment-service.yaml"), schemas: loadEventSchemas(t)}
	e.svcTok = e.token("order-service", auth.TypeService, "payments:write")
	return e
}

// loadEventSchemas compiles contracts/events/*.v1.json by event type.
func loadEventSchemas(t *testing.T) map[string]*jsonschema.Schema {
	t.Helper()
	dir, _ := os.Getwd()
	for !fileExists(filepath.Join(dir, "contracts", "events", "envelope.json")) {
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("contracts/events not found")
		}
		dir = parent
	}
	dir = filepath.Join(dir, "contracts", "events")
	c := jsonschema.NewCompiler()
	files, _ := filepath.Glob(filepath.Join(dir, "*.json"))
	ids := map[string]string{}
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		id := doc.(map[string]any)["$id"].(string)
		if err := c.AddResource(id, doc); err != nil {
			t.Fatal(err)
		}
		if title, ok := doc.(map[string]any)["title"].(string); ok && strings.HasSuffix(f, ".v1.json") {
			ids[strings.TrimSuffix(title, " v1")] = id
		}
	}
	out := map[string]*jsonschema.Schema{}
	for typ, id := range ids {
		s, err := c.Compile(id)
		if err != nil {
			t.Fatalf("compile %s: %v", id, err)
		}
		out[typ] = s
	}
	return out
}

func fileExists(p string) bool { _, err := os.Stat(p); return err == nil }

func (e *env) advance(d time.Duration) { e.clock.Add(int64(d)) }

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
	hdr  http.Header
	raw  string
	body map[string]any
}

func (r resp) errCode() string {
	m, _ := r.body["error"].(map[string]any)
	s, _ := m["code"].(string)
	return s
}

type opt func(*http.Request)

func key(k string) opt       { return func(r *http.Request) { r.Header.Set("Idempotency-Key", k) } }
func header(k, v string) opt { return func(r *http.Request) { r.Header.Set(k, v) } }
func form(v url.Values) opt {
	return func(r *http.Request) { r.Header.Set("Content-Type", "application/x-www-form-urlencoded") }
}
func formBody(v url.Values) io.Reader { return strings.NewReader(v.Encode()) }

var noRedirect = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func (e *env) do(method, target, bearer string, body io.Reader, opts ...opt) resp {
	e.t.Helper()
	if !strings.HasPrefix(target, "http") {
		target = e.srv.URL + target
	}
	req, _ := http.NewRequest(method, target, body)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	for _, o := range opts {
		o(req)
	}
	res, err := noRedirect.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	out := resp{code: res.StatusCode, hdr: res.Header, raw: string(raw)}
	_ = json.Unmarshal(raw, &out.body)
	if !strings.Contains(req.URL.Path, "/mock-gateway/") {
		e.contract.Check(e.t, req, res, raw)
	}
	return out
}

func (e *env) json(method, path, bearer string, body any, opts ...opt) resp {
	e.t.Helper()
	var rdr io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rdr = bytes.NewReader(b)
	}
	return e.do(method, path, bearer, rdr, opts...)
}

const payAmount = 785000 // 78,500 toman

func intentBody(order, user uuid.UUID) map[string]any {
	return map[string]any{"order_id": order, "user_id": user, "amount": map[string]any{"amount": payAmount, "currency": "IRR"},
		"return_url": "https://app.test/result?lang=fa&order_id=" + order.String()}
}

// newIntent opens a payment and returns its id and redirect URL.
func (e *env) newIntent(opts ...opt) (order uuid.UUID, id, redirect string) {
	e.t.Helper()
	order = uuid.New()
	r := e.json("POST", "/internal/v1/payments/intents", e.svcTok, intentBody(order, uuid.New()), append([]opt{key("k-" + order.String())}, opts...)...)
	if r.code != 201 || r.body["status"] != "redirected" {
		e.t.Fatalf("create intent: %d %v", r.code, r.body)
	}
	return order, r.body["id"].(string), r.body["redirect_url"].(string)
}

// act presses a button on the mock bank page and returns the response.
func (e *env) act(redirect, action string) resp {
	e.t.Helper()
	return e.do("POST", redirect, "", formBody(url.Values{"action": {action}}), form(nil))
}

func (e *env) payment(id string) map[string]any {
	e.t.Helper()
	r := e.json("GET", "/internal/v1/payments/"+id, e.svcTok, nil)
	if r.code != 200 {
		e.t.Fatalf("get payment: %d %v", r.code, r.body)
	}
	return r.body
}

type event struct {
	Type, RoutingKey string
	Env              map[string]any
}

// events returns the payment's outbox rows, each checked against its schema.
func (e *env) events(paymentID string) []event {
	e.t.Helper()
	rows, err := e.pool.Query(context.Background(), `SELECT event_type, routing_key, payload FROM outbox WHERE aggregate_id = $1 ORDER BY created_at, id`, paymentID)
	if err != nil {
		e.t.Fatal(err)
	}
	defer rows.Close()
	var out []event
	for rows.Next() {
		var ev event
		var raw []byte
		if err := rows.Scan(&ev.Type, &ev.RoutingKey, &raw); err != nil {
			e.t.Fatal(err)
		}
		_ = json.Unmarshal(raw, &ev.Env)
		doc, _ := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
		s := e.schemas[ev.Type]
		if s == nil {
			e.t.Fatalf("no schema for %s", ev.Type)
		}
		if err := s.Validate(doc); err != nil {
			e.t.Errorf("%s does not match its contract: %v", ev.Type, err)
		}
		out = append(out, ev)
	}
	return out
}

func (e *env) count(sql string, args ...any) int {
	e.t.Helper()
	var n int
	if err := e.pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

func query(t *testing.T, loc string) url.Values {
	t.Helper()
	u, err := url.Parse(loc)
	if err != nil {
		t.Fatal(err)
	}
	return u.Query()
}

// ---- tests --------------------------------------------------------------------------

func TestCreateIntentRules(t *testing.T) {
	e := setup(t)
	order, user := uuid.New(), uuid.New()
	body := intentBody(order, user)

	if r := e.json("POST", "/internal/v1/payments/intents", "", body, key("a")); r.code != 401 {
		t.Fatalf("anonymous: %d", r.code)
	}
	if r := e.json("POST", "/internal/v1/payments/intents", e.token(user.String(), auth.TypeAccess), body, key("a")); r.code != 401 && r.code != 403 {
		t.Fatalf("user token: %d", r.code)
	}
	if r := e.json("POST", "/internal/v1/payments/intents", e.token("x", auth.TypeService, "payments:read"), body, key("a")); r.code != 403 {
		t.Fatalf("read scope: %d", r.code)
	}
	if r := e.json("POST", "/internal/v1/payments/intents", e.svcTok, body); r.code != 400 {
		t.Fatalf("missing Idempotency-Key: %d", r.code)
	}
	bad := []map[string]any{
		{"amount": map[string]any{"amount": 10000, "currency": "AFN"}},
		{"amount": map[string]any{"amount": 0, "currency": "IRR"}},
		{"return_url": "javascript:alert(1)"},
		{"order_id": uuid.Nil},
	}
	for i, patch := range bad {
		b := intentBody(order, user)
		for k, v := range patch {
			b[k] = v
		}
		if r := e.json("POST", "/internal/v1/payments/intents", e.svcTok, b, key("bad-"+string(rune('a'+i)))); r.code != 400 {
			t.Errorf("invalid %v: %d %v", patch, r.code, r.body)
		}
	}
	b := intentBody(order, user)
	b["gateway"] = "nope"
	if r := e.json("POST", "/internal/v1/payments/intents", e.svcTok, b, key("gw")); r.code != 422 || r.errCode() != "UNKNOWN_GATEWAY" {
		t.Fatalf("unknown gateway: %d %v", r.code, r.body)
	}

	r := e.json("POST", "/internal/v1/payments/intents", e.svcTok, body, key("k1"), header("X-Correlation-ID", "corr-pay-1"))
	if r.code != 201 || r.body["status"] != "redirected" || r.hdr.Get("Location") == "" {
		t.Fatalf("create: %d %v", r.code, r.body)
	}
	id, redirect := r.body["id"].(string), r.body["redirect_url"].(string)
	if !strings.HasPrefix(redirect, e.srv.URL+"/api/v1/payments/mock-gateway/MOCK") {
		t.Fatalf("redirect_url: %s", redirect)
	}
	// One intent per order, whatever the key.
	again := e.json("POST", "/internal/v1/payments/intents", e.svcTok, body, key("k2"))
	if again.code != 200 || again.body["id"] != id || again.body["redirect_url"] != redirect {
		t.Fatalf("same order: %d %v", again.code, again.body)
	}
	diff := intentBody(order, user)
	diff["amount"] = map[string]any{"amount": payAmount + 1000, "currency": "IRR"}
	if r := e.json("POST", "/internal/v1/payments/intents", e.svcTok, diff, key("k3")); r.code != 409 || r.errCode() != "PAYMENT_INTENT_MISMATCH" {
		t.Fatalf("different amount: %d %v", r.code, r.body)
	}
	if r := e.json("GET", "/internal/v1/payments/"+uuid.NewString(), e.svcTok, nil); r.code != 404 {
		t.Fatalf("unknown payment: %d", r.code)
	}
	if n := e.count(`SELECT count(*) FROM payment_intents`); n != 1 {
		t.Fatalf("intents: %d", n)
	}
}

func TestPaySucceeds(t *testing.T) {
	e := setup(t)
	order, id, redirect := e.newIntent(header("X-Correlation-ID", "corr-happy"))

	page := e.do("GET", redirect, "", nil)
	if page.code != 200 || !strings.Contains(page.raw, "78,500 تومان") || !strings.Contains(page.raw, "پرداخت موفق") {
		t.Fatalf("bank page: %d %s", page.code, page.raw[:min(300, len(page.raw))])
	}
	if page.hdr.Get("Content-Security-Policy") == "" || page.hdr.Get("X-Frame-Options") != "DENY" {
		t.Fatal("bank page without security headers")
	}

	res := e.act(redirect, "pay")
	if res.code != 303 {
		t.Fatalf("pay: %d %s", res.code, res.raw)
	}
	callback := res.hdr.Get("Location")
	q := query(t, callback)
	if q.Get("Status") != "OK" || q.Get("Authority") == "" || q.Get("Sig") == "" {
		t.Fatalf("callback url: %s", callback)
	}

	// A tampered callback is stored but refused, and changes nothing.
	forged := strings.Replace(callback, "Sig="+q.Get("Sig"), "Sig=00"+q.Get("Sig")[2:], 1)
	if r := e.do("GET", forged, "", nil); r.code != 403 || r.errCode() != "INVALID_CALLBACK_SIGNATURE" {
		t.Fatalf("forged callback: %d %v", r.code, r.body)
	}
	if e.payment(id)["status"] != "redirected" {
		t.Fatal("forged callback changed the payment")
	}

	cb := e.do("GET", callback, "", nil)
	if cb.code != 302 {
		t.Fatalf("callback: %d %v", cb.code, cb.body)
	}
	back := query(t, cb.hdr.Get("Location"))
	if !strings.HasPrefix(cb.hdr.Get("Location"), "https://app.test/result?") || back.Get("payment_status") != "succeeded" ||
		back.Get("payment_id") != id || back.Get("order_id") != order.String() || back.Get("lang") != "fa" {
		t.Fatalf("back to app: %s", cb.hdr.Get("Location"))
	}

	p := e.payment(id)
	if p["status"] != "succeeded" || p["gateway_reference"] == nil || p["verified_at"] == nil || p["redirect_url"] != nil {
		t.Fatalf("payment after verify: %v", p)
	}
	evs := e.events(id)
	if len(evs) != 1 || evs[0].Type != "PaymentSucceeded" || evs[0].RoutingKey != "payment.payment_succeeded" {
		t.Fatalf("events: %+v", evs)
	}
	pl := evs[0].Env["payload"].(map[string]any)
	if evs[0].Env["correlation_id"] != "corr-happy" || pl["order_id"] != order.String() || pl["gateway_reference"] != p["gateway_reference"] {
		t.Fatalf("PaymentSucceeded: %v", evs[0].Env)
	}

	// The same callback again: same redirect, no second effect.
	cb2 := e.do("POST", callback, "", nil)
	if cb2.code != 302 || query(t, cb2.hdr.Get("Location")).Get("payment_status") != "succeeded" {
		t.Fatalf("repeated callback: %d", cb2.code)
	}
	if n := len(e.events(id)); n != 1 {
		t.Fatalf("repeated callback emitted again: %d events", n)
	}
	if n := e.count(`SELECT count(*) FROM gateway_callbacks WHERE intent_id = $1`, id); n != 3 {
		t.Fatalf("stored callbacks: %d", n)
	}
	if n := e.count(`SELECT count(*) FROM gateway_callbacks WHERE intent_id = $1 AND NOT signature_valid`, id); n != 1 {
		t.Fatalf("invalid-signature callbacks: %d", n)
	}
	if n := e.count(`SELECT count(*) FROM payment_attempts WHERE intent_id = $1 AND operation = 'verify' AND outcome = 'paid'`, id); n != 1 {
		t.Fatalf("verify attempts: %d", n)
	}
	// The bank page now says it was paid and offers the way back.
	if again := e.do("GET", redirect, "", nil); !strings.Contains(again.raw, "قبلاً پرداخت شده") {
		t.Fatal("bank page after payment")
	}
	if r := e.act(redirect, "decline"); r.code != 303 || query(t, r.hdr.Get("Location")).Get("Status") != "OK" {
		t.Fatalf("a paid session cannot be declined: %d", r.code)
	}
}

func TestPayFailsOrIsNotTrusted(t *testing.T) {
	e := setup(t)

	for _, tc := range []struct{ action, reason string }{{"decline", "declined"}, {"cancel", "cancelled_by_user"}} {
		_, id, redirect := e.newIntent()
		res := e.act(redirect, tc.action)
		if res.code != 303 || query(t, res.hdr.Get("Location")).Get("Status") != "NOK" {
			t.Fatalf("%s: %d", tc.action, res.code)
		}
		cb := e.do("GET", res.hdr.Get("Location"), "", nil)
		if cb.code != 302 || query(t, cb.hdr.Get("Location")).Get("payment_status") != "failed" {
			t.Fatalf("%s callback: %d %s", tc.action, cb.code, cb.hdr.Get("Location"))
		}
		p := e.payment(id)
		if p["status"] != "failed" || p["failure_reason"] != tc.reason || p["redirect_url"] != nil {
			t.Fatalf("%s: %v", tc.action, p)
		}
		evs := e.events(id)
		if len(evs) != 1 || evs[0].Type != "PaymentFailed" || evs[0].Env["payload"].(map[string]any)["reason"] != tc.reason {
			t.Fatalf("%s events: %+v", tc.action, evs)
		}
	}

	// A correctly signed callback that claims OK while the bank says "not
	// paid yet": the claim is ignored, the payment stays open.
	_, id, redirect := e.newIntent()
	authority := redirect[strings.LastIndex(redirect, "/")+1:]
	claim := "/api/v1/payments/callbacks/mock?" + url.Values{"Authority": {authority}, "Status": {"OK"}, "Sig": {e.gw.Sign(authority, "OK")}}.Encode()
	cb := e.do("GET", claim, "", nil)
	if cb.code != 302 || query(t, cb.hdr.Get("Location")).Get("payment_status") != "pending" {
		t.Fatalf("unverified OK claim: %d %s", cb.code, cb.hdr.Get("Location"))
	}
	if p := e.payment(id); p["status"] != "redirected" || len(e.events(id)) != 0 {
		t.Fatalf("browser claim decided the payment: %v", p)
	}

	// The bank captured a different amount: held for review, never "failed"
	// (the money may have been taken) and never "paid".
	_, id2, redirect2 := e.newIntent()
	auth2 := redirect2[strings.LastIndex(redirect2, "/")+1:]
	if _, err := e.pool.Exec(context.Background(), `UPDATE mockgw.sessions SET amount = amount - 10 WHERE authority = $1`, auth2); err != nil {
		t.Fatal(err)
	}
	res := e.act(redirect2, "pay")
	e.do("GET", res.hdr.Get("Location"), "", nil)
	if p := e.payment(id2); p["status"] != "needs_review" || p["review_reason"] != "amount_mismatch" || !onlyHeld(e.events(id2)) {
		t.Fatalf("amount mismatch: %v", p)
	}

	// Unknown session, unknown gateway, malformed callback.
	unknown := "/api/v1/payments/callbacks/mock?" + url.Values{"Authority": {"MOCKNOPE"}, "Status": {"OK"}, "Sig": {e.gw.Sign("MOCKNOPE", "OK")}}.Encode()
	if r := e.do("GET", unknown, "", nil); r.code != 400 {
		t.Fatalf("unknown authority: %d", r.code)
	}
	if r := e.do("GET", "/api/v1/payments/callbacks/zarinpal?Authority=A", "", nil); r.code != 404 {
		t.Fatalf("unknown gateway: %d", r.code)
	}
	if r := e.do("GET", "/api/v1/payments/callbacks/mock", "", nil); r.code != 400 {
		t.Fatalf("no authority: %d", r.code)
	}

	// Source allowlist: only the gateway's own network may call back.
	e.svc.CallbackAllowlist = map[string][]netip.Prefix{"mock": {netip.MustParsePrefix("10.0.0.0/8")}}
	if r := e.do("GET", claim, "", nil); r.code != 403 || r.errCode() != "CALLBACK_IP_NOT_ALLOWED" {
		t.Fatalf("callback from outside the allowlist: %d %v", r.code, r.body)
	}
	if r := e.do("GET", claim, "", nil, header("X-Real-IP", "10.1.2.3")); r.code != 302 {
		t.Fatalf("callback from the allowlist: %d %v", r.code, r.body)
	}
	e.svc.CallbackAllowlist = nil
}

func TestVerifyJob(t *testing.T) {
	e := setup(t)
	ctx := context.Background()

	// 1) Paid, but the browser never came back.
	_, paidID, paidRedirect := e.newIntent(header("X-Correlation-ID", "corr-lost-callback"))
	if r := e.act(paidRedirect, "pay_no_return"); r.code != 200 || !strings.Contains(r.raw, "مرورگر بسته شد") {
		t.Fatalf("pay_no_return: %d", r.code)
	}
	// 2) Opened and abandoned.
	_, abandonedID, abandonedRedirect := e.newIntent()
	// 3) The gateway could not open a session at all.
	e.gw.failCreate.Store(true)
	order3 := uuid.New()
	r := e.json("POST", "/internal/v1/payments/intents", e.svcTok, intentBody(order3, uuid.New()), key("k-3"))
	if r.code != 503 || r.errCode() != "PAYMENT_GATEWAY_UNAVAILABLE" {
		t.Fatalf("gateway down at create: %d %v", r.code, r.body)
	}
	e.gw.failCreate.Store(false)
	var createdID string
	if err := e.pool.QueryRow(ctx, `SELECT id FROM payment_intents WHERE order_id = $1 AND status = 'created'`, order3).Scan(&createdID); err != nil {
		t.Fatalf("intent kept in created: %v", err)
	}

	// Before 15 minutes the job leaves everything alone.
	e.advance(10 * time.Minute)
	if n, err := e.svc.VerifyPending(ctx); err != nil || n != 0 {
		t.Fatalf("early run: %d %v", n, err)
	}
	if e.payment(paidID)["status"] != "redirected" {
		t.Fatal("verified too early")
	}

	// A verify that times out keeps the payment open for the next run.
	e.advance(6 * time.Minute) // 16m
	e.gw.failVerify.Store(true)
	if n, _ := e.svc.VerifyPending(ctx); n != 0 || e.payment(paidID)["status"] != "redirected" {
		t.Fatal("a failed verify must not close the payment")
	}
	e.gw.failVerify.Store(false)
	if n, err := e.svc.VerifyPending(ctx); err != nil || n != 1 {
		t.Fatalf("16m run: %d %v", n, err)
	}
	if p := e.payment(paidID); p["status"] != "succeeded" {
		t.Fatalf("lost callback not recovered: %v", p)
	}
	if evs := e.events(paidID); len(evs) != 1 || evs[0].Type != "PaymentSucceeded" || evs[0].Env["correlation_id"] != "corr-lost-callback" {
		t.Fatalf("events after recovery: %+v", evs)
	}
	if e.payment(abandonedID)["status"] != "redirected" {
		t.Fatal("abandoned payment closed before its time")
	}

	// After the 20-minute TTL: abandoned → expired (PaymentFailed), never
	// redirected → expired without an event; the bank page refuses to pay.
	e.advance(5 * time.Minute) // 21m
	if r := e.act(abandonedRedirect, "pay"); r.code != 410 {
		t.Fatalf("paying after expiry: %d", r.code)
	}
	if r := e.json("POST", "/internal/v1/payments/intents", e.svcTok, intentBody(order3, uuid.New()), key("k-3b")); r.code != 409 {
		// different user_id for the same order
		t.Fatalf("mismatch: %d", r.code)
	}
	if n, err := e.svc.VerifyPending(ctx); err != nil || n != 2 {
		t.Fatalf("21m run: %d %v", n, err)
	}
	if p := e.payment(abandonedID); p["status"] != "expired" || p["failure_reason"] != "expired" {
		t.Fatalf("abandoned: %v", p)
	}
	if evs := e.events(abandonedID); len(evs) != 1 || evs[0].Env["payload"].(map[string]any)["reason"] != "expired" {
		t.Fatalf("abandoned events: %+v", evs)
	}
	if p := e.payment(createdID); p["status"] != "expired" || len(e.events(createdID)) != 0 {
		t.Fatalf("never-opened intent: %v", p)
	}
	if n, _ := e.svc.VerifyPending(ctx); n != 0 {
		t.Fatal("job must be idempotent")
	}
}

func TestRetryCreateAfterGatewayError(t *testing.T) {
	e := setup(t)
	order, user := uuid.New(), uuid.New()
	e.gw.failCreate.Store(true)
	if r := e.json("POST", "/internal/v1/payments/intents", e.svcTok, intentBody(order, user), key("x1")); r.code != 503 {
		t.Fatalf("first: %d", r.code)
	}
	e.gw.failCreate.Store(false)
	// The 503 released the key: the same key retries and opens the session.
	r := e.json("POST", "/internal/v1/payments/intents", e.svcTok, intentBody(order, user), key("x1"))
	if r.code != 200 || r.body["status"] != "redirected" || r.body["redirect_url"] == nil {
		t.Fatalf("retry: %d %v", r.code, r.body)
	}
	if n := e.count(`SELECT count(*) FROM payment_attempts WHERE operation = 'create'`); n != 2 {
		t.Fatalf("create attempts: %d", n)
	}
	// Past the time to pay, a never-opened intent is not opened any more.
	order2 := uuid.New()
	e.gw.failCreate.Store(true)
	e.json("POST", "/internal/v1/payments/intents", e.svcTok, intentBody(order2, user), key("y1"))
	e.gw.failCreate.Store(false)
	e.advance(21 * time.Minute)
	if r := e.json("POST", "/internal/v1/payments/intents", e.svcTok, intentBody(order2, user), key("y2")); r.code != 422 || r.errCode() != "PAYMENT_CLOSED" {
		t.Fatalf("late open: %d %v", r.code, r.body)
	}
}

func TestRefunds(t *testing.T) {
	e := setup(t)
	refundTok := e.token("admin-service", auth.TypeService, "payments:refund")
	if r := e.json("POST", "/internal/v1/payments/"+uuid.NewString()+"/refund", e.token("admin-service", auth.TypeService, "admin"),
		map[string]any{"amount": map[string]any{"amount": 1000, "currency": "IRR"}, "reason": "one person"}, key("adm-1")); r.code != 403 {
		t.Fatalf("the panel's admin scope refunded directly: %d", r.code)
	}
	_, id, redirect := e.newIntent()
	refund := func(k string, amount int64, opts ...opt) resp {
		return e.json("POST", "/internal/v1/payments/"+id+"/refund", refundTok,
			map[string]any{"amount": map[string]any{"amount": amount, "currency": "IRR"}, "reason": "supplier failed"}, append(opts, key(k))...)
	}

	if r := refund("r0", 1000); r.code != 422 || r.errCode() != "PAYMENT_NOT_REFUNDABLE" {
		t.Fatalf("refund unpaid: %d %v", r.code, r.body)
	}
	if r := e.json("POST", "/internal/v1/payments/"+id+"/refund", e.svcTok,
		map[string]any{"amount": map[string]any{"amount": 1, "currency": "IRR"}, "reason": "x"}, key("r-scope")); r.code != 403 {
		t.Fatalf("payments:write cannot refund: %d", r.code)
	}
	res := e.act(redirect, "pay")
	e.do("GET", res.hdr.Get("Location"), "", nil)

	r1 := refund("r1", 185000)
	if r1.code != 202 || r1.body["status"] != "completed" || r1.body["refund_ref"] != "r1" || r1.body["gateway_reference"] == nil {
		t.Fatalf("partial refund: %d %v", r1.code, r1.body)
	}
	if rp := refund("r1", 185000); rp.code != 202 || rp.body["id"] != r1.body["id"] || rp.hdr.Get("Idempotency-Replayed") != "true" {
		t.Fatalf("replay: %d %v", rp.code, rp.body)
	}
	if r := refund("r2", payAmount); r.code != 422 || r.errCode() != "REFUND_EXCEEDS_PAYMENT" {
		t.Fatalf("too large: %d %v", r.code, r.body)
	}
	p := e.payment(id)
	if p["status"] != "partially_refunded" || p["refunded_amount"].(map[string]any)["amount"] != float64(185000) {
		t.Fatalf("after partial: %v", p)
	}

	// The gateway times out: pending, 503, and the same key finishes it.
	e.gw.failRefund.Store(true)
	if r := refund("r3", payAmount-185000); r.code != 503 || r.errCode() != "PAYMENT_GATEWAY_UNAVAILABLE" {
		t.Fatalf("gateway down: %d %v", r.code, r.body)
	}
	e.gw.failRefund.Store(false)
	r3 := refund("r3", payAmount-185000)
	if r3.code != 202 || r3.body["status"] != "completed" {
		t.Fatalf("retry refund: %d %v", r3.code, r3.body)
	}
	p = e.payment(id)
	refunds := p["refunds"].([]any)
	if p["status"] != "refunded" || p["refunded_amount"].(map[string]any)["amount"] != float64(payAmount) || len(refunds) != 3 {
		t.Fatalf("after full refund: %v", p)
	}
	evs := e.events(id)
	var completed int
	for _, ev := range evs {
		if ev.Type == "RefundCompleted" {
			completed++
		}
	}
	if len(evs) != 3 || completed != 2 {
		t.Fatalf("events: %+v", evs)
	}
	if n := e.count(`SELECT count(*) FROM mockgw.refunds`); n != 2 {
		t.Fatalf("bank refunds: %d", n)
	}
	if r := refund("r4", 1); r.code != 422 {
		t.Fatalf("refund beyond total: %d", r.code)
	}
}

// ---- attack tests (fraud controls, ADR-0011) --------------------------------

// payAt pays the session at the bank and returns the signed callback URL.
// payAt presses a button on the mock bank page ("pay" by default).
func (e *env) payAt(redirect string, action ...string) string {
	e.t.Helper()
	a := "pay"
	if len(action) > 0 {
		a = action[0]
	}
	res := e.act(redirect, a)
	if res.code != 303 {
		e.t.Fatalf("pay: %d %s", res.code, res.raw)
	}
	return res.hdr.Get("Location")
}

func (e *env) exec(sql string, args ...any) {
	e.t.Helper()
	if _, err := e.pool.Exec(context.Background(), sql, args...); err != nil {
		e.t.Fatal(err)
	}
}

// The bank captured another amount than the locked price: the payment is
// neither succeeded nor failed, no event leaves the service, nothing can be
// refunded or settled automatically, and the app is told it is under review.
func TestAttackAmountTampered(t *testing.T) {
	e := setup(t)
	_, id, redirect := e.newIntent()
	callback := e.payAt(redirect)
	e.exec(`UPDATE mockgw.sessions SET amount = amount - 100000
		WHERE authority = (SELECT authority FROM payment_intents WHERE id = $1)`, id)

	cb := e.do("GET", callback, "", nil)
	if cb.code != 302 || query(t, cb.hdr.Get("Location")).Get("payment_status") != "review" {
		t.Fatalf("callback: %d %s", cb.code, cb.hdr.Get("Location"))
	}
	p := e.payment(id)
	paid, _ := p["paid_amount"].(map[string]any)
	if p["status"] != "needs_review" || p["review_reason"] != "amount_mismatch" || paid == nil || paid["amount"] != float64(payAmount-100000) {
		t.Fatalf("payment: %v", p)
	}
	if evs := e.events(id); !onlyHeld(evs) {
		t.Fatalf("a held payment emits only PaymentHeldForReview: %+v", evs)
	}
	// Not refundable, not re-verified, not changed by a repeated callback.
	r := e.json("POST", "/internal/v1/payments/"+id+"/refund", e.token("admin", auth.TypeService, "payments:refund"),
		map[string]any{"amount": map[string]any{"amount": 1000, "currency": "IRR"}, "reason": "x"}, key("r-"+id))
	if r.code != 422 {
		t.Fatalf("refund of a held payment: %d %v", r.code, r.body)
	}
	e.advance(time.Hour)
	if _, err := e.svc.VerifyPending(context.Background()); err != nil {
		t.Fatal(err)
	}
	_ = e.do("GET", callback, "", nil)
	if p := e.payment(id); p["status"] != "needs_review" || !onlyHeld(e.events(id)) {
		t.Fatalf("held payment changed: %v", p)
	}
}

// A paid bank receipt cannot settle a second order.
func TestAttackReceiptReplayedForAnotherOrder(t *testing.T) {
	e := setup(t)
	_, idA, redirectA := e.newIntent()
	if cb := e.do("GET", e.payAt(redirectA), "", nil); cb.code != 302 {
		t.Fatalf("A: %d", cb.code)
	}
	refA := e.payment(idA)["gateway_reference"].(string)

	_, idB, redirectB := e.newIntent()
	callbackB := e.payAt(redirectB)
	e.exec(`UPDATE mockgw.sessions SET reference = $2
		WHERE authority = (SELECT authority FROM payment_intents WHERE id = $1)`, idB, refA)
	if cb := e.do("GET", callbackB, "", nil); cb.code != 302 || query(t, cb.hdr.Get("Location")).Get("payment_status") != "review" {
		t.Fatalf("B callback: %d %s", cb.code, cb.hdr.Get("Location"))
	}
	if p := e.payment(idB); p["status"] != "needs_review" || p["review_reason"] != "reference_reused" || p["gateway_reference"] != nil {
		t.Fatalf("B: %v", p)
	}
	if !onlyHeld(e.events(idB)) || e.payment(idA)["status"] != "succeeded" || len(e.events(idA)) != 1 {
		t.Fatal("A or B events changed")
	}
}

// Twenty copies of the same callback at once: one verified payment, one event.
func TestAttackConcurrentCallbacks(t *testing.T) {
	e := setup(t)
	_, id, redirect := e.newIntent()
	callback := e.payAt(redirect)
	var wg sync.WaitGroup
	codes := make([]int, 20)
	for i := range codes {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			codes[i] = e.do("GET", callback, "", nil).code
		}(i)
	}
	wg.Wait()
	for i, c := range codes {
		if c != 302 {
			t.Fatalf("callback %d: %d", i, c)
		}
	}
	evs := e.events(id)
	if len(evs) != 1 || evs[0].Type != "PaymentSucceeded" || e.payment(id)["status"] != "succeeded" {
		t.Fatalf("events after concurrent callbacks: %+v", evs)
	}
}

// Ten simultaneous requests to pay one order, each with its own key: one
// payment exists for the order.
func TestAttackConcurrentIntentsForOneOrder(t *testing.T) {
	e := setup(t)
	order, user := uuid.New(), uuid.New()
	var wg sync.WaitGroup
	ids := make([]string, 10)
	for i := range ids {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			r := e.json("POST", "/internal/v1/payments/intents", e.svcTok, intentBody(order, user), key(fmt.Sprintf("c-%d", i)))
			if r.code == 200 || r.code == 201 {
				ids[i], _ = r.body["id"].(string)
			}
		}(i)
	}
	wg.Wait()
	for i, id := range ids {
		if id == "" || id != ids[0] {
			t.Fatalf("request %d got %q, first %q", i, id, ids[0])
		}
	}
	if n := e.count(`SELECT count(*) FROM payment_intents WHERE order_id = $1`, order); n != 1 {
		t.Fatalf("intents for one order: %d", n)
	}
	// The same order with another amount is refused, not a second payment.
	body := intentBody(order, user)
	body["amount"] = map[string]any{"amount": payAmount + 1000, "currency": "IRR"}
	if r := e.json("POST", "/internal/v1/payments/intents", e.svcTok, body, key("c-other")); r.code != 409 {
		t.Fatalf("other amount for the same order: %d %v", r.code, r.body)
	}
}

// onlyHeld: a held payment emits exactly one event, PaymentHeldForReview,
// and never PaymentSucceeded or PaymentFailed.
func onlyHeld(evs []event) bool {
	return len(evs) == 1 && evs[0].Type == "PaymentHeldForReview"
}
