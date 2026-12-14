//go:build integration

// Package integration runs order-service over HTTP against real PostgreSQL
// (testcontainers) with stub pricing, catalog and identity services, and
// validates every response against contracts/openapi/order-service.yaml.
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
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/siavashbnd/jslmport/services/order-service/internal/adapters/clients"
	httpadapter "github.com/siavashbnd/jslmport/services/order-service/internal/adapters/http"
	"github.com/siavashbnd/jslmport/services/order-service/internal/adapters/postgres"
	"github.com/siavashbnd/jslmport/services/order-service/internal/app"
	"github.com/siavashbnd/jslmport/services/order-service/migrations"
	"github.com/siavashbnd/jslmport/shared/go/auth"
	"github.com/siavashbnd/jslmport/shared/go/contracttest"
	"github.com/siavashbnd/jslmport/shared/go/httpclient"
	"github.com/siavashbnd/jslmport/shared/go/idempotency"
	"github.com/siavashbnd/jslmport/shared/go/migrator"
	"github.com/siavashbnd/jslmport/shared/go/retry"
	"github.com/siavashbnd/jslmport/shared/go/server"
	"github.com/siavashbnd/jslmport/shared/go/testinfra"
)

const clientSecret = "test-client-secret-0123456789abcdef0123"

var (
	roshanProduct = uuid.MustParse("11111111-1111-4111-8111-111111111111")
	roshanNumber  = "+93791234567" // +9379 → ROSHAN in the stub catalog
	awccNumber    = "+93701234567" // +9370 → AWCC
	unknownNumber = "+93751234567" // no operator
)

// ---- stub peers -------------------------------------------------------------------

type stubQuote struct {
	ID, UserID        uuid.UUID
	ExpiresAt         time.Time
	ConsumedAt        *time.Time
	ConsumedByOrderID *uuid.UUID
}

// stubPricing mimics pricing-service's internal quote API: tokens must come
// from the stub identity, consume is single-use and idempotent on order_id.
type stubPricing struct {
	mu     sync.Mutex
	quotes map[uuid.UUID]*stubQuote
	now    func() time.Time
	tokens *stubIdentity

	down               atomic.Bool
	loseNextConsumeAck atomic.Bool // apply the consume, then answer 503
	rejectNextToken    atomic.Bool
	consumeCalls       atomic.Int32
}

func (p *stubPricing) add(user uuid.UUID, ttl time.Duration) uuid.UUID {
	p.mu.Lock()
	defer p.mu.Unlock()
	id := uuid.New()
	p.quotes[id] = &stubQuote{ID: id, UserID: user, ExpiresAt: p.now().Add(ttl)}
	return id
}

func (p *stubPricing) quoteJSON(q *stubQuote) map[string]any {
	return map[string]any{
		"id": q.ID, "user_id": q.UserID, "product_id": roshanProduct,
		"product": map[string]any{"code": "ROSHAN-AIRTIME-100", "type": "airtime", "operator_code": "ROSHAN",
			"name_fa": "شارژ ۱۰۰ افغانی", "name_prs": "کریدت ۱۰۰ افغانی", "name_ps": "۱۰۰ افغانۍ کریډیټ", "name_en": "100 AFN airtime",
			"data_mb": nil, "validity_days": nil},
		"face_value": map[string]any{"amount": 10000, "currency": "AFN"},
		"pay_amount": map[string]any{"amount": 1521000, "currency": "IRR"},
		"fx_rate_id": uuid.MustParse("33333333-3333-4333-8333-333333333333"), "fx_rate": "14000.50000000",
		"breakdown":  map[string]any{"total": map[string]any{"amount": 1521000, "currency": "IRR"}, "fx_source": "manual:test"},
		"expires_at": q.ExpiresAt, "consumed_at": q.ConsumedAt, "consumed_by_order_id": q.ConsumedByOrderID,
	}
}

func writeErr(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `{"error":{"code":%q,"message":"stub","details":{},"request_id":"x"}}`, code)
}

func (p *stubPricing) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if p.down.Load() {
		writeErr(w, 503, "SERVICE_UNAVAILABLE")
		return
	}
	tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !p.tokens.valid(tok) || p.rejectNextToken.CompareAndSwap(true, false) {
		writeErr(w, 401, "UNAUTHORIZED")
		return
	}
	m := regexp.MustCompile(`^/internal/v1/pricing/quotes/([0-9a-f-]+)(/consume)?$`).FindStringSubmatch(r.URL.Path)
	if m == nil {
		writeErr(w, 404, "NOT_FOUND")
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	q := p.quotes[uuid.MustParse(m[1])]
	if q == nil {
		writeErr(w, 404, "NOT_FOUND")
		return
	}
	if m[2] != "" {
		p.consumeCalls.Add(1)
		var in struct{ OrderID, UserID uuid.UUID }
		_ = json.NewDecoder(r.Body).Decode(&struct {
			OrderID *uuid.UUID `json:"order_id"`
			UserID  *uuid.UUID `json:"user_id"`
		}{&in.OrderID, &in.UserID})
		switch {
		case q.ConsumedByOrderID != nil && *q.ConsumedByOrderID == in.OrderID: // replay
		case q.ConsumedByOrderID != nil:
			writeErr(w, 409, "QUOTE_ALREADY_CONSUMED")
			return
		case in.UserID != q.UserID:
			writeErr(w, 422, "QUOTE_USER_MISMATCH")
			return
		case !p.now().Before(q.ExpiresAt):
			writeErr(w, 422, "QUOTE_EXPIRED")
			return
		default:
			now := p.now()
			q.ConsumedAt, q.ConsumedByOrderID = &now, &in.OrderID
		}
		if p.loseNextConsumeAck.CompareAndSwap(true, false) {
			writeErr(w, 503, "SERVICE_UNAVAILABLE")
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(p.quoteJSON(q))
}

type stubIdentity struct {
	mu     sync.Mutex
	issued map[string]bool
	calls  atomic.Int32
}

func (s *stubIdentity) valid(t string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.issued[t]
}

func (s *stubIdentity) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var in map[string]any
	_ = json.NewDecoder(r.Body).Decode(&in)
	if r.URL.Path != "/internal/v1/auth/token" || in["client_id"] != "order-service" || in["client_secret"] != clientSecret {
		writeErr(w, 401, "UNAUTHORIZED")
		return
	}
	n := s.calls.Add(1)
	t := fmt.Sprintf("svc-token-%d", n)
	s.mu.Lock()
	s.issued[t] = true
	s.mu.Unlock()
	_ = json.NewEncoder(w).Encode(map[string]any{"access_token": t, "token_type": "Bearer", "expires_in": 600, "scope": []string{"pricing:consume"}})
}

func stubCatalog() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch m := r.URL.Query().Get("msisdn"); {
		case strings.HasPrefix(m, "+9379"):
			_, _ = w.Write([]byte(`{"id":"44444444-4444-4444-8444-444444444444","code":"ROSHAN","name":"Roshan","country_code":"AF","msisdn_prefixes":["+9379"],"active":true}`))
		case strings.HasPrefix(m, "+9370"):
			_, _ = w.Write([]byte(`{"id":"55555555-5555-4555-8555-555555555555","code":"AWCC","name":"AWCC","country_code":"AF","msisdn_prefixes":["+9370"],"active":true}`))
		default:
			writeErr(w, 422, "OPERATOR_NOT_DETECTED")
		}
	})
}

// stubPayments mimics payment-service's intent API: idempotent per order.
type stubPayments struct {
	mu      sync.Mutex
	intents map[string]map[string]any // order_id -> intent
	tokens  *stubIdentity
	calls   atomic.Int32
	down    atomic.Bool
	closed  atomic.Bool // answer with a closed (failed) intent
	last    struct {
		body        map[string]any
		correlation string
		key         string
	}
}

func (p *stubPayments) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.calls.Add(1)
	if p.down.Load() {
		writeErr(w, 503, "PAYMENT_GATEWAY_UNAVAILABLE")
		return
	}
	if !p.tokens.valid(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")) {
		writeErr(w, 401, "UNAUTHORIZED")
		return
	}
	if r.Method == http.MethodGet && r.URL.Path == "/internal/v1/payments" {
		// Reconciliation list (read-only).
		p.mu.Lock()
		defer p.mu.Unlock()
		items := []map[string]any{}
		for _, it := range p.intents {
			items = append(items, it)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"items": items, "next_cursor": nil})
		return
	}
	if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/internal/v1/payments/") {
		id := strings.TrimPrefix(r.URL.Path, "/internal/v1/payments/")
		p.mu.Lock()
		defer p.mu.Unlock()
		for _, it := range p.intents {
			if it["id"] == id {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(it)
				return
			}
		}
		writeErr(w, 404, "NOT_FOUND")
		return
	}
	if r.Method != http.MethodPost || r.URL.Path != "/internal/v1/payments/intents" || r.Header.Get("Idempotency-Key") == "" {
		writeErr(w, 400, "VALIDATION_FAILED")
		return
	}
	var in map[string]any
	_ = json.NewDecoder(r.Body).Decode(&in)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.last.body, p.last.correlation, p.last.key = in, r.Header.Get("X-Correlation-ID"), r.Header.Get("Idempotency-Key")
	oid, _ := in["order_id"].(string)
	it, ok := p.intents[oid]
	if !ok {
		id := uuid.NewString()
		it = map[string]any{"id": id, "order_id": oid, "status": "redirected", "redirect_url": "https://gw.test/pay/" + id}
		p.intents[oid] = it
	}
	if p.closed.Load() {
		it["status"], it["redirect_url"] = "failed", nil
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(map[bool]int{true: 200, false: 201}[ok])
	_ = json.NewEncoder(w).Encode(it)
}

// stubProviders mimics provider-engine: submit is idempotent per order,
// retry is checked with the caller's own bearer token.
type stubProviders struct {
	mu        sync.Mutex
	orders    map[string]map[string]any // order_id -> supplier order
	tokens    *stubIdentity
	mode      atomic.Value // submit: accept | refuse | down | conflict | noprov
	retryMode atomic.Value // retry: accept | forbidden | down | conflict
	submits   atomic.Int32
	keys      []string
	retries   []struct{ bearer, key string }
}

func (p *stubProviders) str(v *atomic.Value, def string) string {
	if s, ok := v.Load().(string); ok && s != "" {
		return s
	}
	return def
}

func (p *stubProviders) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	bearer := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	w.Header().Set("Content-Type", "application/json")
	if strings.HasSuffix(r.URL.Path, "/retry") {
		p.mu.Lock()
		p.retries = append(p.retries, struct{ bearer, key string }{bearer, r.Header.Get("Idempotency-Key")})
		p.mu.Unlock()
		if p.tokens.valid(bearer) {
			// order-service's own account may not retry.
			writeErr(w, 403, "FORBIDDEN")
			return
		}
		switch p.str(&p.retryMode, "accept") {
		case "forbidden":
			writeErr(w, 403, "FORBIDDEN")
		case "down":
			writeErr(w, 503, "UNAVAILABLE")
		case "conflict":
			writeErr(w, 409, "SUPPLIER_ORDER_NOT_RETRYABLE")
		default:
			id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/internal/v1/providers/orders/"), "/retry")
			p.mu.Lock()
			defer p.mu.Unlock()
			for _, so := range p.orders {
				if so["id"] == id {
					so["status"] = "accepted"
					w.WriteHeader(202)
					_ = json.NewEncoder(w).Encode(so)
					return
				}
			}
			writeErr(w, 404, "NOT_FOUND")
		}
		return
	}
	if !p.tokens.valid(bearer) {
		writeErr(w, 401, "UNAUTHORIZED")
		return
	}
	if r.Method == http.MethodGet {
		p.mu.Lock()
		defer p.mu.Unlock()
		items := []map[string]any{}
		for _, so := range p.orders {
			items = append(items, so)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"items": items, "next_cursor": nil})
		return
	}
	p.submits.Add(1)
	switch p.str(&p.mode, "accept") {
	case "down":
		writeErr(w, 503, "UNAVAILABLE")
		return
	case "refuse":
		writeErr(w, 422, "PRODUCT_UNAVAILABLE")
		return
	case "noprov":
		writeErr(w, 422, "NO_PROVIDER_AVAILABLE")
		return
	case "conflict":
		writeErr(w, 409, "IDEMPOTENCY_KEY_MISMATCH")
		return
	}
	var in map[string]any
	_ = json.NewDecoder(r.Body).Decode(&in)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.keys = append(p.keys, r.Header.Get("Idempotency-Key"))
	oid, _ := in["order_id"].(string)
	so, ok := p.orders[oid]
	if !ok {
		so = map[string]any{"id": uuid.NewString(), "order_id": oid, "product_id": in["product_id"], "operator_code": "ROSHAN",
			"face_value": in["face_value"], "status": "accepted", "provider_code": nil, "provider_reference": nil, "error": nil}
		p.orders[oid] = so
	}
	w.WriteHeader(map[bool]int{true: 200, false: 202}[ok])
	_ = json.NewEncoder(w).Encode(so)
}

// supplier returns the supplier order made for an order.
func (p *stubProviders) supplier(orderID string) map[string]any {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.orders[orderID]
}

// ---- environment ----------------------------------------------------------------

type env struct {
	t        *testing.T
	srv      *httptest.Server
	pool     *pgxpool.Pool
	key      *rsa.PrivateKey
	clock    *atomic.Int64
	pricing  *stubPricing
	payments *stubPayments
	provider *stubProviders
	identity *stubIdentity
	svc      *app.Service
	contract *contracttest.Contract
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
	ident := &stubIdentity{issued: map[string]bool{}}
	pr := &stubPricing{quotes: map[uuid.UUID]*stubQuote{}, now: now, tokens: ident}
	identSrv, prSrv, catSrv := httptest.NewServer(ident), httptest.NewServer(pr), httptest.NewServer(stubCatalog())
	t.Cleanup(identSrv.Close)
	t.Cleanup(prSrv.Close)
	t.Cleanup(catSrv.Close)
	pay := &stubPayments{intents: map[string]map[string]any{}, tokens: ident}
	paySrv := httptest.NewServer(pay)
	t.Cleanup(paySrv.Close)
	prov := &stubProviders{orders: map[string]map[string]any{}, tokens: ident}
	provSrv := httptest.NewServer(prov)
	t.Cleanup(provSrv.Close)

	hc := httpclient.New(httpclient.Options{Timeout: 2 * time.Second, Retry: retry.Policy{MaxRetries: 0, BaseDelay: time.Millisecond, MaxDelay: time.Millisecond}})
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	tokens := &auth.ClientCredentials{
		URL: identSrv.URL + "/internal/v1/auth/token", ClientID: "order-service", ClientSecret: clientSecret, HTTP: hc}
	svc := &app.Service{
		Repo:             postgres.New(pool),
		Pricing:          &clients.Pricing{BaseURL: prSrv.URL, HTTP: hc, Tokens: tokens},
		Catalog:          &clients.Catalog{BaseURL: catSrv.URL, HTTP: hc},
		Payments:         &clients.Payments{BaseURL: paySrv.URL, HTTP: hc, Tokens: tokens},
		PaymentList:      &clients.Payments{BaseURL: paySrv.URL, HTTP: hc, Tokens: tokens},
		Providers:        &clients.Providers{BaseURL: provSrv.URL, HTTP: hc, Tokens: tokens},
		PaymentReturnURL: "https://app.test/payment-result?src=app",
		Log:              log,
		Now:              now,
		// Generous limits so feature tests are not bound by the fraud caps;
		// the risk tests set their own.
		Risk: app.RiskLimits{UserDailyOrders: 1000, UserDailyAmount: 1 << 50, RecipientDailyOrders: 1000,
			RecipientDailyUsers: 1000, BurstOrders: 1000, BurstWindow: time.Minute},
	}
	h := &httpadapter.Handler{
		Svc:         svc,
		Verifier:    &auth.Verifier{Keys: auth.StaticKeySet{"k1": &key.PublicKey}, Issuer: "iss", Audience: "aud"},
		Idempotency: idempotency.PostgresStore{DB: pool},
	}
	router := server.NewRouter(log, nil)
	h.Routes(router)
	srv := httptest.NewServer(router)
	t.Cleanup(srv.Close)
	return &env{t: t, srv: srv, pool: pool, key: key, clock: clock, pricing: pr, payments: pay, provider: prov, identity: ident, svc: svc,
		contract: contracttest.Load(t, "order-service.yaml")}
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
	hdr  http.Header
	body map[string]any
}

func (r resp) errCode() string {
	m, _ := r.body["error"].(map[string]any)
	s, _ := m["code"].(string)
	return s
}

type opt func(*http.Request)

func key(k string) opt { return func(r *http.Request) { r.Header.Set("Idempotency-Key", k) } }
func correlation(c string) opt {
	return func(r *http.Request) { r.Header.Set("X-Correlation-ID", c) }
}

func (e *env) call(method, path, bearer string, body any, opts ...opt) resp {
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
	for _, o := range opts {
		o(req)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	out := resp{code: res.StatusCode, hdr: res.Header}
	_ = json.Unmarshal(raw, &out.body)
	e.contract.Check(e.t, req, res, raw)
	return out
}

func (e *env) order(userTok, quote, msisdn, k string, opts ...opt) resp {
	e.t.Helper()
	return e.call("POST", "/api/v1/orders", userTok, map[string]any{"quote_id": quote, "recipient_msisdn": msisdn}, append(opts, key(k))...)
}

type outboxRow struct {
	Type, RoutingKey string
	Env              map[string]any
}

func (e *env) outbox(orderID string) []outboxRow {
	e.t.Helper()
	rows, err := e.pool.Query(context.Background(), `SELECT event_type, routing_key, payload FROM outbox WHERE aggregate_id = $1 ORDER BY created_at, id`, orderID)
	if err != nil {
		e.t.Fatal(err)
	}
	defer rows.Close()
	var out []outboxRow
	for rows.Next() {
		var r outboxRow
		var raw []byte
		if err := rows.Scan(&r.Type, &r.RoutingKey, &raw); err != nil {
			e.t.Fatal(err)
		}
		_ = json.Unmarshal(raw, &r.Env)
		out = append(out, r)
	}
	return out
}

func (e *env) exec(sql string, args ...any) {
	e.t.Helper()
	if _, err := e.pool.Exec(context.Background(), sql, args...); err != nil {
		e.t.Fatal(err)
	}
}

// ---- tests ------------------------------------------------------------------------

func TestCreateOrderFlow(t *testing.T) {
	e := setup(t)
	user, other := uuid.New(), uuid.New()
	userTok, otherTok := e.token(user.String(), auth.TypeAccess), e.token(other.String(), auth.TypeAccess)
	q := e.pricing.add(user, 10*time.Minute).String()
	body := map[string]any{"quote_id": q, "recipient_msisdn": roshanNumber}

	if r := e.call("POST", "/api/v1/orders", "", body, key("k0")); r.code != 401 {
		t.Fatalf("anonymous: %d", r.code)
	}
	if r := e.call("POST", "/api/v1/orders", userTok, body); r.code != 400 {
		t.Fatalf("missing Idempotency-Key: %d", r.code)
	}
	if r := e.order(userTok, q, "+989121234567", "k-bad-msisdn"); r.code != 400 {
		t.Fatalf("Iranian recipient: %d %v", r.code, r.body)
	}
	if r := e.order(userTok, uuid.NewString(), roshanNumber, "k-unknown"); r.code != 422 || r.errCode() != "QUOTE_NOT_FOUND" {
		t.Fatalf("unknown quote: %d %v", r.code, r.body)
	}
	if r := e.order(otherTok, q, roshanNumber, "k-other"); r.code != 422 || r.errCode() != "QUOTE_NOT_FOUND" {
		t.Fatalf("someone else's quote: %d %v", r.code, r.body)
	}
	if r := e.order(userTok, q, awccNumber, "k-awcc"); r.code != 422 || r.errCode() != "MSISDN_OPERATOR_MISMATCH" {
		t.Fatalf("AWCC number for Roshan product: %d %v", r.code, r.body)
	}
	if r := e.order(userTok, q, unknownNumber, "k-unknown-op"); r.code != 422 || r.errCode() != "OPERATOR_NOT_DETECTED" {
		t.Fatalf("unknown operator: %d %v", r.code, r.body)
	}
	if e.pricing.consumeCalls.Load() != 0 {
		t.Fatal("refused requests must not consume the quote")
	}

	r := e.order(userTok, q, roshanNumber, "k1", correlation("corr-test-1"))
	if r.code != 201 || r.body["status"] != "Created" || r.hdr.Get("Idempotency-Replayed") != "" {
		t.Fatalf("create: %d %v", r.code, r.body)
	}
	id := r.body["id"].(string)
	if !regexp.MustCompile(`^ORD-\d{8}-\d{6,}$`).MatchString(r.body["order_no"].(string)) {
		t.Fatalf("order_no: %v", r.body["order_no"])
	}
	price := r.body["price_snapshot"].(map[string]any)
	if price["quote_id"] != q || price["fx_rate"] != "14000.50000000" || r.body["pay_amount"].(map[string]any)["amount"] != 1521000.0 {
		t.Fatalf("price snapshot: %v", r.body)
	}
	if ps := r.body["product_snapshot"].(map[string]any); ps["operator_code"] != "ROSHAN" || ps["name_ps"] == "" {
		t.Fatalf("product snapshot: %v", ps)
	}
	if r.body["correlation_id"] != "corr-test-1" {
		t.Fatalf("correlation id: %v", r.body["correlation_id"])
	}

	// Same key, same body: the same order (CLAUDE.md §4 scenario 6).
	r2 := e.order(userTok, q, roshanNumber, "k1")
	if r2.code != 201 || r2.body["id"] != id || r2.hdr.Get("Idempotency-Replayed") != "true" {
		t.Fatalf("replay: %d %v", r2.code, r2.body)
	}
	// Same key, other body: 409.
	if r := e.order(userTok, q, "+93799999999", "k1"); r.code != 409 || r.errCode() != "IDEMPOTENCY_KEY_MISMATCH" {
		t.Fatalf("key reuse: %d %v", r.code, r.body)
	}
	// New key, same quote: the quote is single-use.
	if r := e.order(userTok, q, roshanNumber, "k2"); r.code != 409 || r.errCode() != "QUOTE_ALREADY_CONSUMED" {
		t.Fatalf("second order on one quote: %d %v", r.code, r.body)
	}

	// Reading: owner only.
	if r := e.call("GET", "/api/v1/orders/"+id, userTok, nil); r.code != 200 || r.body["id"] != id {
		t.Fatalf("get: %d", r.code)
	}
	if r := e.call("GET", "/api/v1/orders/"+id, otherTok, nil); r.code != 404 {
		t.Fatalf("other user's order: %d", r.code)
	}
	if r := e.call("GET", "/api/v1/orders/not-a-uuid", userTok, nil); r.code != 404 {
		t.Fatalf("bad id: %d", r.code)
	}
	if r := e.call("GET", "/api/v1/orders", otherTok, nil); r.code != 200 || len(r.body["items"].([]any)) != 0 {
		t.Fatalf("other user's list: %v", r.body)
	}
	if r := e.call("GET", "/api/v1/orders?status=Created", userTok, nil); r.code != 200 || len(r.body["items"].([]any)) != 1 || r.body["next_cursor"] != nil {
		t.Fatalf("list: %v", r.body)
	}
	if r := e.call("GET", "/api/v1/orders?status=nope", userTok, nil); r.code != 400 {
		t.Fatalf("bad status filter: %d", r.code)
	}
	tl := e.call("GET", "/api/v1/orders/"+id+"/timeline", userTok, nil)
	entries := tl.body["entries"].([]any)
	if tl.code != 200 || len(entries) != 1 || entries[0].(map[string]any)["to_status"] != "Created" || entries[0].(map[string]any)["actor"] != "user" {
		t.Fatalf("timeline: %v", tl.body)
	}

	// OrderCreated was written to the outbox in the same transaction.
	ob := e.outbox(id)
	if len(ob) != 1 || ob[0].Type != "OrderCreated" || ob[0].RoutingKey != "order.order_created" ||
		ob[0].Env["correlation_id"] != "corr-test-1" || ob[0].Env["producer"] != "order-service" {
		t.Fatalf("outbox: %+v", ob)
	}
	if p := ob[0].Env["payload"].(map[string]any); p["quote_id"] != q || p["recipient_msisdn"] != roshanNumber {
		t.Fatalf("payload: %v", p)
	}

	// The price snapshot never changes, whatever pricing does later.
	var snap string
	_ = e.pool.QueryRow(context.Background(), `SELECT price_snapshot->>'fx_rate' FROM orders WHERE id = $1`, id).Scan(&snap)
	if snap != "14000.50000000" {
		t.Fatal(snap)
	}

	// Cancel by the user, once; history keeps both rows.
	if r := e.call("POST", "/api/v1/orders/"+id+"/cancel", otherTok, nil); r.code != 404 {
		t.Fatalf("cancel someone else's: %d", r.code)
	}
	if r := e.call("POST", "/api/v1/orders/"+id+"/cancel", userTok, nil); r.code != 200 || r.body["status"] != "Cancelled" {
		t.Fatalf("cancel: %d %v", r.code, r.body)
	}
	if r := e.call("POST", "/api/v1/orders/"+id+"/cancel", userTok, nil); r.code != 409 || r.errCode() != "INVALID_TRANSITION" {
		t.Fatalf("cancel twice: %d %v", r.code, r.body)
	}
	if tl := e.call("GET", "/api/v1/orders/"+id+"/timeline", userTok, nil); len(tl.body["entries"].([]any)) != 2 {
		t.Fatalf("timeline after cancel: %v", tl.body)
	}
}

func TestQuoteExpiryAndPeerFailures(t *testing.T) {
	e := setup(t)
	user := uuid.New()
	tok := e.token(user.String(), auth.TypeAccess)

	// Scenario 7: expired quote.
	expired := e.pricing.add(user, time.Minute).String()
	e.clock.Store(int64(2 * time.Minute))
	if r := e.order(tok, expired, roshanNumber, "k-exp"); r.code != 422 || r.errCode() != "QUOTE_EXPIRED" {
		t.Fatalf("expired: %d %v", r.code, r.body)
	}
	e.clock.Store(0)

	// Pricing down: 503, and the key is released so the client can retry.
	q := e.pricing.add(user, 10*time.Minute).String()
	e.pricing.down.Store(true)
	if r := e.order(tok, q, roshanNumber, "k-down"); r.code != 503 || r.errCode() != "PRICING_UNAVAILABLE" {
		t.Fatalf("pricing down: %d %v", r.code, r.body)
	}
	e.pricing.down.Store(false)

	// The consume is applied but its answer is lost: the retry with the same
	// key maps to the same order id, so pricing replays instead of refusing.
	e.pricing.loseNextConsumeAck.Store(true)
	if r := e.order(tok, q, roshanNumber, "k-down"); r.code != 503 {
		t.Fatalf("lost ack: %d %v", r.code, r.body)
	}
	r := e.order(tok, q, roshanNumber, "k-down")
	if r.code != 201 {
		t.Fatalf("retry after lost ack: %d %v", r.code, r.body)
	}

	// A rejected service token is refreshed once, transparently.
	calls := e.identity.calls.Load()
	e.pricing.rejectNextToken.Store(true)
	q2 := e.pricing.add(user, 10*time.Minute).String()
	if r := e.order(tok, q2, roshanNumber, "k-token"); r.code != 201 {
		t.Fatalf("token refresh: %d %v", r.code, r.body)
	}
	if e.identity.calls.Load() != calls+1 {
		t.Fatalf("expected one new token, identity calls %d -> %d", calls, e.identity.calls.Load())
	}
}

func TestExpirySweeperCancelsUnpaid(t *testing.T) {
	e := setup(t)
	user := uuid.New()
	tok := e.token(user.String(), auth.TypeAccess)
	r := e.order(tok, e.pricing.add(user, 10*time.Minute).String(), roshanNumber, "k1")
	if r.code != 201 {
		t.Fatal(r.code)
	}
	id := r.body["id"].(string)
	if n, err := e.svc.ExpireUnpaid(context.Background()); err != nil || n != 0 {
		t.Fatalf("fresh order expired: %d %v", n, err)
	}
	e.clock.Store(int64(31 * time.Minute))
	if n, err := e.svc.ExpireUnpaid(context.Background()); err != nil || n != 1 {
		t.Fatalf("sweep: %d %v", n, err)
	}
	tl := e.call("GET", "/api/v1/orders/"+id+"/timeline", tok, nil)
	last := tl.body["entries"].([]any)[1].(map[string]any)
	if tl.body["status"] != "Cancelled" || last["actor"] != "system" || last["reason"] != "unpaid for 30 minutes" {
		t.Fatalf("timeline: %v", tl.body)
	}
	if n, _ := e.svc.ExpireUnpaid(context.Background()); n != 0 {
		t.Fatal("already cancelled orders must be skipped")
	}
}

func TestAdminActionsAndInternalAPI(t *testing.T) {
	e := setup(t)
	user := uuid.New()
	userTok := e.token(user.String(), auth.TypeAccess)
	admin := e.token("svc:admin-service", auth.TypeService, "admin")
	reader := e.token("svc:reader", auth.TypeService, "orders:read")
	act := map[string]any{"admin_id": "admin-7", "reason": "provider back online"}

	r := e.order(userTok, e.pricing.add(user, 10*time.Minute).String(), roshanNumber, "k1")
	id := r.body["id"].(string)

	if r := e.call("GET", "/internal/v1/orders/"+id, userTok, nil); r.code != 401 {
		t.Fatalf("user token on internal API: %d", r.code)
	}
	if r := e.call("GET", "/internal/v1/orders/"+id, reader, nil); r.code != 200 {
		t.Fatalf("reader get: %d", r.code)
	}
	if r := e.call("POST", "/internal/v1/orders/"+id+"/retry", reader, act, key("r0")); r.code != 403 {
		t.Fatalf("reader retry: %d", r.code)
	}
	if r := e.call("POST", "/internal/v1/orders/"+id+"/retry", admin, map[string]any{"admin_id": "a", "reason": ""}, key("r-bad")); r.code != 400 {
		t.Fatalf("retry without reason: %d", r.code)
	}
	if r := e.call("POST", "/internal/v1/orders/"+id+"/retry", admin, act, key("r1")); r.code != 409 || r.errCode() != "INVALID_TRANSITION" {
		t.Fatalf("retry a Created order: %d %v", r.code, r.body)
	}

	// Simulate the saga (M1.7) leaving the order in SupplierFailed after payment.
	payment := uuid.New()
	e.exec(`UPDATE orders SET status = 'SupplierFailed', payment_id = $2, version = version + 1 WHERE id = $1`, id, payment)

	if r := e.call("GET", "/internal/v1/orders?stuck=true", admin, nil); len(r.body["items"].([]any)) != 1 {
		t.Fatalf("stuck list: %v", r.body)
	}
	r = e.call("POST", "/internal/v1/orders/"+id+"/retry", admin, act, key("r2"))
	if r.code != 200 || r.body["status"] != "Processing" {
		t.Fatalf("retry: %d %v", r.code, r.body)
	}
	if r := e.call("POST", "/internal/v1/orders/"+id+"/retry", admin, act, key("r2")); r.code != 200 || r.hdr.Get("Idempotency-Replayed") != "true" {
		t.Fatalf("retry replay: %d", r.code)
	}

	e.exec(`UPDATE orders SET status = 'SupplierFailed', version = version + 1 WHERE id = $1`, id)
	refundAct := map[string]any{"admin_id": "admin-7", "reason": "all providers failed"}
	r = e.call("POST", "/internal/v1/orders/"+id+"/refund", admin, refundAct, key("f1"))
	if r.code != 202 || r.body["status"] != "pending" || r.body["requested_by"] != "admin-7" {
		t.Fatalf("refund request: %d %v", r.code, r.body)
	}
	// The requester cannot approve their own request.
	if r := e.call("POST", "/internal/v1/orders/"+id+"/refund/approve", admin, refundAct, key("f1a")); r.code != 403 || r.errCode() != "SAME_ADMIN_NOT_ALLOWED" {
		t.Fatalf("self-approval: %d %v", r.code, r.body)
	}
	if o := e.call("GET", "/internal/v1/orders/"+id, admin, nil); o.body["status"] != "SupplierFailed" {
		t.Fatalf("a request alone must not move the order: %v", o.body["status"])
	}
	r = e.call("POST", "/internal/v1/orders/"+id+"/refund/approve", admin,
		map[string]any{"admin_id": "admin-9", "reason": "checked with the provider"}, key("f1b"))
	if r.code != 200 || r.body["order"].(map[string]any)["status"] != "RefundPending" || r.body["refund_request"].(map[string]any)["decided_by"] != "admin-9" {
		t.Fatalf("refund approve: %d %v", r.code, r.body)
	}
	if r := e.call("POST", "/internal/v1/orders/"+id+"/cancel", admin, act); r.code != 409 {
		t.Fatalf("cancel after payment: %d", r.code)
	}

	ob := e.outbox(id)
	types := []string{}
	for _, x := range ob {
		types = append(types, x.Type)
	}
	if strings.Join(types, ",") != "OrderCreated,OrderProcessing,RefundRequested" {
		t.Fatalf("outbox events: %v", types)
	}
	rp := ob[2].Env["payload"].(map[string]any)
	if rp["payment_id"] != payment.String() || rp["actor"] != "admin" || rp["reason"] != "all providers failed" ||
		rp["amount"].(map[string]any)["amount"] != 1521000.0 {
		t.Fatalf("RefundRequested payload: %v", rp)
	}
	for _, x := range ob {
		if x.Env["correlation_id"] != ob[0].Env["correlation_id"] {
			t.Fatal("every event of an order must share its correlation id")
		}
	}

	tl := e.call("GET", "/internal/v1/orders/"+id+"/timeline", admin, nil)
	entries := tl.body["entries"].([]any)
	lastE := entries[len(entries)-1].(map[string]any)
	if lastE["to_status"] != "RefundPending" || lastE["actor"] != "admin" || lastE["actor_id"] != "admin-9" {
		t.Fatalf("timeline: %v", entries)
	}

	// Refund without a payment is refused.
	r = e.order(userTok, e.pricing.add(user, 10*time.Minute).String(), roshanNumber, "k2")
	id2 := r.body["id"].(string)
	e.exec(`UPDATE orders SET status = 'SupplierFailed' WHERE id = $1`, id2)
	if r := e.call("POST", "/internal/v1/orders/"+id2+"/refund", admin, refundAct, key("f2")); r.code != 422 || r.errCode() != "PAYMENT_NOT_FOUND" {
		t.Fatalf("refund without payment: %d %v", r.code, r.body)
	}

	// Every admin action is in the audit log, and the chain verifies.
	au := e.call("GET", "/internal/v1/audit?target_id="+id, admin, nil)
	var actions []string
	for _, x := range au.body["items"].([]any) {
		actions = append(actions, x.(map[string]any)["action"].(string))
	}
	if strings.Join(actions, ",") != "refund.approved,refund.requested,order.retry" {
		t.Fatalf("audit: %v", actions)
	}
	if v := e.call("GET", "/internal/v1/audit/verify", admin, nil); v.body["ok"] != true || v.body["entries"] != 3.0 {
		t.Fatalf("audit verify: %v", v.body)
	}
	if r := e.call("GET", "/internal/v1/audit", reader, nil); r.code != 403 {
		t.Fatalf("reader reads audit: %d", r.code)
	}
}

func TestPaginationAndConcurrency(t *testing.T) {
	e := setup(t)
	user := uuid.New()
	tok := e.token(user.String(), auth.TypeAccess)
	for i := range 3 {
		if r := e.order(tok, e.pricing.add(user, 10*time.Minute).String(), roshanNumber, fmt.Sprintf("p%d", i)); r.code != 201 {
			t.Fatal(r.code)
		}
	}
	p1 := e.call("GET", "/api/v1/orders?limit=2", tok, nil)
	cur, _ := p1.body["next_cursor"].(string)
	if len(p1.body["items"].([]any)) != 2 || cur == "" {
		t.Fatalf("page 1: %v", p1.body)
	}
	p2 := e.call("GET", "/api/v1/orders?limit=2&cursor="+cur, tok, nil)
	if len(p2.body["items"].([]any)) != 1 || p2.body["next_cursor"] != nil {
		t.Fatalf("page 2: %v", p2.body)
	}
	if r := e.call("GET", "/api/v1/orders?cursor=not*base64", tok, nil); r.code != 400 {
		t.Fatalf("bad cursor: %d", r.code)
	}
	if r := e.call("GET", "/api/v1/orders?limit=500", tok, nil); r.code != 400 {
		t.Fatalf("limit over 100: %d", r.code)
	}

	// Ten parallel creates with one key: one order, never two.
	q := e.pricing.add(user, 10*time.Minute).String()
	var wg sync.WaitGroup
	codes := make([]int, 10)
	for i := range codes {
		wg.Go(func() { codes[i] = e.order(tok, q, roshanNumber, "same-key").code })
	}
	wg.Wait()
	for _, c := range codes {
		if c != 201 && c != 409 {
			t.Fatalf("parallel create codes: %v", codes)
		}
	}
	var n int
	_ = e.pool.QueryRow(context.Background(), `SELECT count(*) FROM orders WHERE price_snapshot->>'quote_id' = $1`, q).Scan(&n)
	if n != 1 {
		t.Fatalf("orders for one quote: %d", n)
	}

	// Parallel cancels: exactly one wins, the others see INVALID_TRANSITION.
	r := e.order(tok, e.pricing.add(user, 10*time.Minute).String(), roshanNumber, "c1")
	id := r.body["id"].(string)
	var ok atomic.Int32
	for range 8 {
		wg.Go(func() {
			if e.call("POST", "/api/v1/orders/"+id+"/cancel", tok, nil).code == 200 {
				ok.Add(1)
			}
		})
	}
	wg.Wait()
	var hist int
	_ = e.pool.QueryRow(context.Background(), `SELECT count(*) FROM order_status_history WHERE order_id = $1`, id).Scan(&hist)
	if ok.Load() != 1 || hist != 2 {
		t.Fatalf("parallel cancel: %d succeeded, %d history rows", ok.Load(), hist)
	}
}

func TestPayOrder(t *testing.T) {
	e := setup(t)
	user, other := uuid.New(), uuid.New()
	userTok, otherTok := e.token(user.String(), auth.TypeAccess), e.token(other.String(), auth.TypeAccess)
	newOrder := func(k string) string {
		r := e.order(userTok, e.pricing.add(user, 10*time.Minute).String(), roshanNumber, k, correlation("corr-"+k))
		if r.code != 201 {
			t.Fatalf("create %s: %d %v", k, r.code, r.body)
		}
		return r.body["id"].(string)
	}
	id := newOrder("pay-1")
	pay := func(tok, oid, k string, body any) resp {
		return e.call("POST", "/api/v1/orders/"+oid+"/pay", tok, body, key(k))
	}

	if r := e.call("POST", "/api/v1/orders/"+id+"/pay", userTok, nil); r.code != 400 {
		t.Fatalf("missing Idempotency-Key: %d", r.code)
	}
	if r := pay(otherTok, id, "p-other", nil); r.code != 404 {
		t.Fatalf("someone else's order: %d", r.code)
	}

	// Payment service down: the order stays Created and nothing is linked.
	e.payments.down.Store(true)
	if r := pay(userTok, id, "p-down", nil); r.code != 503 || r.errCode() != "PAYMENT_UNAVAILABLE" {
		t.Fatalf("payment down: %d %v", r.code, r.body)
	}
	e.payments.down.Store(false)
	if r := e.call("GET", "/api/v1/orders/"+id, userTok, nil); r.body["status"] != "Created" || r.body["payment_id"] != nil {
		t.Fatalf("after failed pay: %v", r.body)
	}

	r := pay(userTok, id, "p-1", map[string]any{"gateway": "mock"})
	if r.code != 200 || r.body["redirect_url"] == nil {
		t.Fatalf("pay: %d %v", r.code, r.body)
	}
	pid := r.body["payment_id"].(string)
	last := e.payments.last
	if last.correlation != "corr-pay-1" || last.key != "pay-"+id+"-mock" || last.body["gateway"] != "mock" {
		t.Fatalf("payment request: %+v", last)
	}
	if last.body["user_id"] != user.String() || last.body["order_id"] != id {
		t.Fatalf("payment request ids: %v", last.body)
	}
	if amt := last.body["amount"].(map[string]any); amt["amount"] != float64(1521000) || amt["currency"] != "IRR" {
		t.Fatalf("amount must be the order's snapshot: %v", amt)
	}
	if ru := last.body["return_url"].(string); ru != "https://app.test/payment-result?order_id="+id+"&src=app" {
		t.Fatalf("return_url: %s", ru)
	}
	o := e.call("GET", "/api/v1/orders/"+id, userTok, nil)
	if o.body["status"] != "AwaitingPayment" || o.body["payment_id"] != pid {
		t.Fatalf("order after pay: %v", o.body)
	}
	tl := e.call("GET", "/api/v1/orders/"+id+"/timeline", userTok, nil)
	entries := tl.body["entries"].([]any)
	lastEntry := entries[len(entries)-1].(map[string]any)
	if len(entries) != 2 || lastEntry["to_status"] != "AwaitingPayment" || lastEntry["actor"] != "system" || lastEntry["reason"] != "payment started" {
		t.Fatalf("timeline: %v", entries)
	}

	// Paying again (new key, same gateway): same payment, no new history.
	again := pay(userTok, id, "p-2", map[string]any{"gateway": "mock"})
	if again.code != 200 || again.body["payment_id"] != pid {
		t.Fatalf("pay again: %d %v", again.code, again.body)
	}
	if n := len(e.call("GET", "/api/v1/orders/"+id+"/timeline", userTok, nil).body["entries"].([]any)); n != 2 {
		t.Fatalf("history grew on repeated pay: %d", n)
	}
	// Same key, same request: replayed by the idempotency layer.
	if rp := pay(userTok, id, "p-1", map[string]any{"gateway": "mock"}); rp.code != 200 || rp.hdr.Get("Idempotency-Replayed") != "true" {
		t.Fatalf("replay: %d %v", rp.code, rp.hdr)
	}

	// The payment closed meanwhile (failed/expired): nothing left to pay.
	e.payments.closed.Store(true)
	if r := pay(userTok, id, "p-3", nil); r.code != 422 || r.errCode() != "PAYMENT_CLOSED" {
		t.Fatalf("closed payment: %d %v", r.code, r.body)
	}
	e.payments.closed.Store(false)

	// A cancelled order cannot be paid, and payment-service is not called.
	id2 := newOrder("pay-2")
	if c := e.call("POST", "/api/v1/orders/"+id2+"/cancel", userTok, nil); c.code != 200 {
		t.Fatalf("cancel: %d", c.code)
	}
	before := e.payments.calls.Load()
	if r := pay(userTok, id2, "p-4", nil); r.code != 409 || r.errCode() != "INVALID_TRANSITION" {
		t.Fatalf("pay cancelled: %d %v", r.code, r.body)
	}
	if e.payments.calls.Load() != before {
		t.Fatal("payment-service called for a cancelled order")
	}
	// An AwaitingPayment order can still be cancelled by its user.
	if c := e.call("POST", "/api/v1/orders/"+id+"/cancel", userTok, nil); c.code != 200 || c.body["status"] != "Cancelled" {
		t.Fatalf("cancel awaiting payment: %d %v", c.code, c.body)
	}
}
