//go:build integration

// Package integration runs provider-engine over HTTP against real
// PostgreSQL (testcontainers) with the real mock suppliers, validates every
// JSON response against contracts/openapi/provider-engine.yaml and every
// emitted event against contracts/events. The Attack* tests are the
// negative tests of ADR-0012.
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
	mrand "math/rand/v2"
	"net/http"
	"net/http/httptest"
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

	httpadapter "github.com/siavashbnd/jslmport/services/provider-engine/internal/adapters/http"
	"github.com/siavashbnd/jslmport/services/provider-engine/internal/adapters/postgres"
	"github.com/siavashbnd/jslmport/services/provider-engine/internal/adapters/provider/mockprovider"
	"github.com/siavashbnd/jslmport/services/provider-engine/internal/app"
	"github.com/siavashbnd/jslmport/services/provider-engine/migrations"
	"github.com/siavashbnd/jslmport/shared/go/auth"
	"github.com/siavashbnd/jslmport/shared/go/contracttest"
	"github.com/siavashbnd/jslmport/shared/go/idempotency"
	"github.com/siavashbnd/jslmport/shared/go/migrator"
	"github.com/siavashbnd/jslmport/shared/go/money"
	"github.com/siavashbnd/jslmport/shared/go/server"
	"github.com/siavashbnd/jslmport/shared/go/testinfra"
)

// fakeCatalog plays catalog-service: one published product of operator
// ROSHAN (100 AFN) supplied by mock (priority 10) and mock2 (priority 20).
type fakeCatalog struct {
	product  app.Product
	mappings []app.Mapping
}

func (c *fakeCatalog) Product(_ context.Context, id uuid.UUID) (*app.Product, error) {
	if id != c.product.ID {
		return nil, nil
	}
	p := c.product
	return &p, nil
}

func (c *fakeCatalog) Mappings(context.Context, uuid.UUID) ([]app.Mapping, error) {
	return c.mappings, nil
}

func (c *fakeCatalog) DetectOperator(_ context.Context, msisdn string) (string, error) {
	if strings.HasPrefix(msisdn, "+9379") {
		return "ROSHAN", nil
	}
	if strings.HasPrefix(msisdn, "+9370") {
		return "AWCC", nil
	}
	return "", nil
}

var face = money.Money{Amount: 10000, Currency: "AFN"}

type env struct {
	t        *testing.T
	srv      *httptest.Server
	pool     *pgxpool.Pool
	key      *rsa.PrivateKey
	clock    *atomic.Int64
	svc      *app.Service
	mock     *mockprovider.Provider
	down     *atomic.Bool
	catalog  *fakeCatalog
	contract *contracttest.Contract
	schemas  map[string]*jsonschema.Schema
	orderTok string
	adminTok string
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
	now := func() time.Time { return time.Now().UTC().Truncate(time.Microsecond).Add(time.Duration(clock.Load())) }
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	down := &atomic.Bool{}
	secret := []byte("test-supplier-secret")
	mock := &mockprovider.Provider{DB: pool, ProviderCode: "mock", Secret: secret, Now: now, Down: down.Load}
	mock2 := &mockprovider.Provider{DB: pool, ProviderCode: "mock2", Secret: secret, Now: now}
	cat := &fakeCatalog{
		product: app.Product{ID: uuid.New(), OperatorCode: "ROSHAN", FaceValue: face, Status: "published"},
		mappings: []app.Mapping{
			{ProviderCode: "mock", ProviderSKU: "ROSHAN-AIRTIME-100", Priority: 10, Active: true},
			{ProviderCode: "mock2", ProviderSKU: "R100", Priority: 20, Active: true},
		},
	}
	repo := postgres.New(pool)
	svc := &app.Service{
		Repo: repo, Catalog: cat, Providers: map[string]app.Provider{"mock": mock, "mock2": mock2},
		Config: app.Config{RatePerSecond: 1000, Burst: 1000, BreakerFailures: 3, BreakerOpenFor: time.Hour},
		Log:    log, Now: now,
	}
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	h := &httpadapter.Handler{
		Svc:         svc,
		Verifier:    &auth.Verifier{Keys: auth.StaticKeySet{"k1": &key.PublicKey}, Issuer: "iss", Audience: "aud"},
		Idempotency: idempotency.PostgresStore{DB: pool},
	}
	router := server.NewRouter(log, nil)
	h.Routes(router)
	srv := httptest.NewServer(router)
	t.Cleanup(srv.Close)

	e := &env{t: t, srv: srv, pool: pool, key: key, clock: clock, svc: svc, mock: mock, down: down, catalog: cat,
		contract: contracttest.Load(t, "provider-engine.yaml"), schemas: loadEventSchemas(t)}
	e.orderTok = e.token("order-service", "providers:write")
	e.adminTok = e.token("admin-service", "admin")
	return e
}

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

func (e *env) token(sub string, scopes ...string) string {
	now := time.Now()
	c := auth.Claims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer: "iss", Subject: sub, Audience: jwt.ClaimStrings{"aud"},
			IssuedAt: jwt.NewNumericDate(now), ExpiresAt: jwt.NewNumericDate(now.Add(time.Hour)),
		},
		Type: auth.TypeService, Scope: scopes,
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, c)
	tok.Header["kid"] = "k1"
	s, _ := tok.SignedString(e.key)
	return s
}

type resp struct {
	code int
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

func (e *env) send(method, path, bearer string, body []byte, opts ...opt) resp {
	e.t.Helper()
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req, _ := http.NewRequest(method, e.srv.URL+path, rdr)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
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
	out := resp{code: res.StatusCode, raw: string(raw)}
	_ = json.Unmarshal(raw, &out.body)
	e.contract.Check(e.t, req, res, raw)
	return out
}

func (e *env) json(method, path, bearer string, body any, opts ...opt) resp {
	e.t.Helper()
	var b []byte
	if body != nil {
		b, _ = json.Marshal(body)
	}
	return e.send(method, path, bearer, b, opts...)
}

// number returns a random ROSHAN number ending in suffix (the mock
// supplier's scenario, see package mockprovider).
func number(suffix string) string { return fmt.Sprintf("+9379%03d%s", mrand.IntN(1000), suffix) }

func (e *env) body(order uuid.UUID, msisdn string) map[string]any {
	return map[string]any{"order_id": order, "product_id": e.catalog.product.ID, "recipient_msisdn": msisdn,
		"face_value": map[string]any{"amount": face.Amount, "currency": face.Currency}}
}

// submit sends a new top-up and returns the supplier order id.
func (e *env) submit(suffix string) (order uuid.UUID, id string) {
	e.t.Helper()
	order = uuid.New()
	r := e.json("POST", "/internal/v1/providers/orders", e.orderTok, e.body(order, number(suffix)), key("k-"+order.String()))
	if r.code != 202 || r.body["status"] != "accepted" {
		e.t.Fatalf("submit: %d %v", r.code, r.body)
	}
	return order, r.body["id"].(string)
}

func (e *env) get(id string) map[string]any {
	e.t.Helper()
	r := e.json("GET", "/internal/v1/providers/orders/"+id, e.orderTok, nil)
	if r.code != 200 {
		e.t.Fatalf("get: %d %v", r.code, r.body)
	}
	return r.body
}

func attempts(o map[string]any) []map[string]any {
	var out []map[string]any
	for _, a := range o["attempts"].([]any) {
		out = append(out, a.(map[string]any))
	}
	return out
}

func (e *env) dispatch() {
	e.t.Helper()
	if _, err := e.svc.Dispatch(context.Background(), 100); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) pollDue() int {
	e.t.Helper()
	n, err := e.svc.PollDue(context.Background(), 100)
	if err != nil {
		e.t.Fatal(err)
	}
	return n
}

// sentToSupplier counts the top-ups the mock supplier holds for an order.
func (e *env) sentToSupplier(order uuid.UUID) int {
	e.t.Helper()
	var n int
	if err := e.pool.QueryRow(context.Background(), `SELECT count(*) FROM mockprov.orders WHERE request_ref LIKE $1`,
		"TP-"+order.String()+"-%").Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

type event struct {
	Type    string
	Payload map[string]any
}

// events returns the supplier order's outbox rows, each checked against its schema.
func (e *env) events(id string) []event {
	e.t.Helper()
	rows, err := e.pool.Query(context.Background(), `SELECT event_type, payload FROM outbox WHERE aggregate_id = $1 ORDER BY created_at, id`, id)
	if err != nil {
		e.t.Fatal(err)
	}
	defer rows.Close()
	var out []event
	for rows.Next() {
		var typ string
		var raw []byte
		if err := rows.Scan(&typ, &raw); err != nil {
			e.t.Fatal(err)
		}
		var env map[string]any
		_ = json.Unmarshal(raw, &env)
		doc, _ := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
		if s := e.schemas[typ]; s == nil {
			e.t.Fatalf("no schema for %s", typ)
		} else if err := s.Validate(doc); err != nil {
			e.t.Errorf("%s does not match its contract: %v", typ, err)
		}
		p, _ := env["payload"].(map[string]any)
		out = append(out, event{Type: typ, Payload: p})
	}
	return out
}

func types(evs []event) string {
	var s []string
	for _, e := range evs {
		s = append(s, e.Type)
	}
	return strings.Join(s, ",")
}

// ---- happy path -----------------------------------------------------------------

func TestHappyPath(t *testing.T) {
	e := setup(t)
	order, id := e.submit("5555")
	e.dispatch()
	o := e.get(id)
	if o["status"] != "succeeded" || o["provider_code"] != "mock" || o["provider_reference"] == nil {
		t.Fatalf("%v", o)
	}
	a := attempts(o)
	if len(a) != 1 || a[0]["status"] != "succeeded" || a[0]["requested_by"] != "system" {
		t.Fatalf("%v", a)
	}
	if d := a[0]["delivered_amount"].(map[string]any); d["amount"].(float64) != float64(face.Amount) {
		t.Fatalf("delivered %v", d)
	}
	if got := types(e.events(id)); got != "SupplierOrderCreated,SupplierOrderSucceeded" {
		t.Fatalf("events %s", got)
	}
	if e.sentToSupplier(order) != 1 {
		t.Fatal("not exactly one top-up at the supplier")
	}
	// Data minimisation: the recipient number is not handed out.
	if strings.Contains(fmt.Sprint(o), "+9379") {
		t.Fatal("response contains the recipient number")
	}
	// Supplier responses are stored with the number masked.
	var raw string
	_ = e.pool.QueryRow(context.Background(), `SELECT raw_response_redacted::text FROM provider_requests WHERE order_id = $1`, order).Scan(&raw)
	if strings.Contains(raw, "+9379") && !strings.Contains(raw, "***") {
		t.Fatalf("raw response not redacted: %s", raw)
	}
	// Health and products endpoints answer per contract.
	e.svc.CheckHealth(context.Background())
	if r := e.json("GET", "/internal/v1/providers/health", e.adminTok, nil); r.code != 200 || len(r.body["items"].([]any)) != 2 {
		t.Fatalf("health %d %v", r.code, r.body)
	}
	if r := e.json("GET", "/internal/v1/providers/mock/products", e.orderTok, nil); r.code != 200 {
		t.Fatalf("products %d", r.code)
	}
	if r := e.json("GET", "/internal/v1/providers/nope/products", e.orderTok, nil); r.code != 404 {
		t.Fatalf("unknown supplier %d", r.code)
	}
}

// ---- 1. duplicate / replay / concurrent -----------------------------------------

func TestAttackResubmitSameOrder(t *testing.T) {
	e := setup(t)
	order := uuid.New()
	msisdn := number("5555")
	first := e.json("POST", "/internal/v1/providers/orders", e.orderTok, e.body(order, msisdn), key("a-"+order.String()))
	if first.code != 202 {
		t.Fatalf("%d %v", first.code, first.body)
	}
	// Same order, another Idempotency-Key (e.g. a retried saga step): same order back, nothing new.
	again := e.json("POST", "/internal/v1/providers/orders", e.orderTok, e.body(order, msisdn), key("b-"+order.String()))
	if again.code != 200 || again.body["id"] != first.body["id"] {
		t.Fatalf("resubmit: %d %v", again.code, again.body)
	}
	// Same order with another number or amount: refused.
	other := e.body(order, number("4444"))
	if r := e.json("POST", "/internal/v1/providers/orders", e.orderTok, other, key("c-"+order.String())); r.code != 409 || r.errCode() != app.CodeOrderMismatch {
		t.Fatalf("other number: %d %v", r.code, r.body)
	}
	// Same Idempotency-Key with another body: refused by the idempotency layer.
	if r := e.json("POST", "/internal/v1/providers/orders", e.orderTok, other, key("a-"+order.String())); r.code != 409 {
		t.Fatalf("key reuse: %d %v", r.code, r.body)
	}
	e.dispatch()
	e.dispatch()
	if n := e.sentToSupplier(order); n != 1 {
		t.Fatalf("%d top-ups for one order", n)
	}
}

func TestAttackConcurrentSubmitsAndDispatchers(t *testing.T) {
	e := setup(t)
	order := uuid.New()
	msisdn := number("5555")
	var wg sync.WaitGroup
	ids := make(chan string, 20)
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := e.json("POST", "/internal/v1/providers/orders", e.orderTok, e.body(order, msisdn), key(fmt.Sprintf("k%d-%s", i, order)))
			if r.code == 200 || r.code == 202 {
				ids <- r.body["id"].(string)
			}
		}()
	}
	wg.Wait()
	close(ids)
	seen := map[string]bool{}
	for id := range ids {
		seen[id] = true
	}
	if len(seen) != 1 {
		t.Fatalf("%d supplier orders for one order", len(seen))
	}
	// Five dispatchers race for the same pending request.
	for range 5 {
		wg.Add(1)
		go func() { defer wg.Done(); _, _ = e.svc.Dispatch(context.Background(), 10) }()
	}
	wg.Wait()
	if n := e.sentToSupplier(order); n != 1 {
		t.Fatalf("%d top-ups sent for one order", n)
	}
}

// The database itself refuses a second live request for an order, even if
// the code had a bug.
func TestAttackDatabaseRefusesSecondLiveRequest(t *testing.T) {
	e := setup(t)
	order, id := e.submit("0005") // stays processing
	e.dispatch()
	_, err := e.pool.Exec(context.Background(), `INSERT INTO provider_requests (id, supplier_order_id, order_id, provider_code,
		provider_sku, attempt, request_ref, status, requested_by, created_at, updated_at)
		VALUES ($1, $2, $3, 'mock2', 'R100', 2, $4, 'pending', 'attacker', now(), now())`,
		uuid.New(), id, order, "TP-"+order.String()+"-2")
	if err == nil {
		t.Fatal("a second live request was stored")
	}
}

// ---- 2. tampered amount / operator -------------------------------------------------

func TestAttackTamperedFaceValueOrOperator(t *testing.T) {
	e := setup(t)
	b := e.body(uuid.New(), number("5555"))
	b["face_value"] = map[string]any{"amount": face.Amount * 10, "currency": "AFN"}
	if r := e.json("POST", "/internal/v1/providers/orders", e.orderTok, b, key(uuid.NewString())); r.code != 422 || r.errCode() != app.CodeFaceValueMismatch {
		t.Fatalf("tampered amount: %d %v", r.code, r.body)
	}
	b = e.body(uuid.New(), "+93701230000") // AWCC number, ROSHAN product
	if r := e.json("POST", "/internal/v1/providers/orders", e.orderTok, b, key(uuid.NewString())); r.code != 422 || r.errCode() != app.CodeOperatorMismatch {
		t.Fatalf("wrong operator: %d %v", r.code, r.body)
	}
	b = e.body(uuid.New(), "+989121234567") // not an Afghan number
	if r := e.json("POST", "/internal/v1/providers/orders", e.orderTok, b, key(uuid.NewString())); r.code != 400 {
		t.Fatalf("foreign number: %d %v", r.code, r.body)
	}
	var n int
	_ = e.pool.QueryRow(context.Background(), `SELECT count(*) FROM supplier_orders`).Scan(&n)
	if n != 0 {
		t.Fatalf("%d refused orders were stored", n)
	}
}

// The supplier reports a top-up of another amount: held for a person, never a success.
func TestAttackWrongDeliveredAmountHeldForReview(t *testing.T) {
	e := setup(t)
	_, id := e.submit("0006")
	e.dispatch()
	o := e.get(id)
	if o["status"] != "needs_review" || attempts(o)[0]["status"] != "needs_review" {
		t.Fatalf("%v", o)
	}
	if got := types(e.events(id)); got != "SupplierOrderCreated,SupplierOrderUnderReview" {
		t.Fatalf("events %s (only 'under review' may be announced, no success or failure)", got)
	}
	r := e.json("POST", "/internal/v1/providers/orders/"+id+"/retry", e.adminTok,
		map[string]any{"admin_id": "ops-1", "reason": "try again"}, key(uuid.NewString()))
	if r.code != 409 || r.errCode() != app.CodeNotRetryable {
		t.Fatalf("retry of a reviewed top-up: %d %v", r.code, r.body)
	}
}

// ---- 4. failed / unknown never retried automatically -----------------------------------

func TestDefinitiveFailureOnlyManualRetry(t *testing.T) {
	e := setup(t)
	order, id := e.submit("0001") // mock refuses: OPERATOR_UNAVAILABLE
	e.dispatch()
	o := e.get(id)
	if o["status"] != "failed" {
		t.Fatalf("%v", o)
	}
	evs := e.events(id)
	if types(evs) != "SupplierOrderCreated,SupplierOrderFailed" {
		t.Fatalf("events %s", types(evs))
	}
	if er := evs[1].Payload["error"].(map[string]any); er["code"] != "OPERATOR_UNAVAILABLE" || er["retryable"] != true {
		t.Fatalf("error %v", er)
	}
	// Nothing happens by itself, however long we wait.
	for range 5 {
		e.advance(time.Hour)
		e.dispatch()
		e.pollDue()
	}
	if a := attempts(e.get(id)); len(a) != 1 {
		t.Fatalf("automatic retry: %d attempts", len(a))
	}
	// Only an admin, with a reason, and with the admin scope.
	if r := e.json("POST", "/internal/v1/providers/orders/"+id+"/retry", e.orderTok,
		map[string]any{"admin_id": "x", "reason": "y"}, key(uuid.NewString())); r.code != 403 {
		t.Fatalf("order-service may not retry: %d", r.code)
	}
	if r := e.json("POST", "/internal/v1/providers/orders/"+id+"/retry", e.adminTok,
		map[string]any{"admin_id": " ", "reason": "y"}, key(uuid.NewString())); r.code != 400 {
		t.Fatalf("anonymous retry: %d %v", r.code, r.body)
	}
	r := e.json("POST", "/internal/v1/providers/orders/"+id+"/retry", e.adminTok,
		map[string]any{"admin_id": "ops-1", "reason": "operator back up"}, key(uuid.NewString()))
	if r.code != 202 {
		t.Fatalf("retry: %d %v", r.code, r.body)
	}
	a := attempts(r.body)
	if len(a) != 2 || a[1]["provider_code"] != "mock2" || a[1]["requested_by"] != "admin:ops-1" {
		t.Fatalf("retry should move to the supplier that has not failed: %v", a)
	}
	e.dispatch()
	if o := e.get(id); o["status"] != "succeeded" {
		t.Fatalf("%v", o)
	}
	// mock refused it (its books show a failure), mock2 topped up once.
	var ok int
	_ = e.pool.QueryRow(context.Background(), `SELECT count(*) FROM mockprov.orders WHERE status = 'succeeded' AND request_ref LIKE $1`,
		"TP-"+order.String()+"-%").Scan(&ok)
	if ok != 1 {
		t.Fatalf("%d successful top-ups", ok)
	}
	// After a success no retry is possible.
	if r := e.json("POST", "/internal/v1/providers/orders/"+id+"/retry", e.adminTok,
		map[string]any{"admin_id": "ops-2", "reason": "again"}, key(uuid.NewString())); r.code != 409 {
		t.Fatalf("retry after success: %d %v", r.code, r.body)
	}
	if got := types(e.events(id)); got != "SupplierOrderCreated,SupplierOrderFailed,SupplierOrderCreated,SupplierOrderSucceeded" {
		t.Fatalf("events %s", got)
	}
}

// The answer is lost after the supplier executed the top-up. The engine
// must neither send again nor fail (refund) the order: it asks for the status.
func TestAttackUnknownIsNeverResentNorFailed(t *testing.T) {
	e := setup(t)
	order, id := e.submit("0002")
	e.dispatch()
	o := e.get(id)
	if o["status"] != "unknown" || attempts(o)[0]["status"] != "unknown" {
		t.Fatalf("%v", o)
	}
	if got := types(e.events(id)); got != "SupplierOrderCreated,SupplierOrderUnderReview" {
		t.Fatalf("events %s (unknown announces only 'under review')", got)
	}
	e.dispatch()
	r := e.json("POST", "/internal/v1/providers/orders/"+id+"/retry", e.adminTok,
		map[string]any{"admin_id": "ops-1", "reason": "customer called"}, key(uuid.NewString()))
	if r.code != 409 || r.errCode() != app.CodeNotRetryable {
		t.Fatalf("retry while unknown: %d %v", r.code, r.body)
	}
	if e.pollDue() != 0 {
		t.Fatal("polled before the first poll delay")
	}
	e.advance(31 * time.Second)
	if e.pollDue() != 1 {
		t.Fatal("not polled")
	}
	if o := e.get(id); o["status"] != "succeeded" {
		t.Fatalf("%v", o)
	}
	if n := e.sentToSupplier(order); n != 1 {
		t.Fatalf("%d top-ups", n)
	}
	if got := types(e.events(id)); got != "SupplierOrderCreated,SupplierOrderUnderReview,SupplierOrderSucceeded" {
		t.Fatalf("events %s", got)
	}
}

func TestUnknownResolvedAsFailure(t *testing.T) {
	e := setup(t)
	_, id := e.submit("0003")
	e.dispatch()
	e.advance(31 * time.Second)
	e.pollDue()
	o := e.get(id)
	if o["status"] != "failed" || o["error"].(map[string]any)["code"] != "INSUFFICIENT_PROVIDER_BALANCE" {
		t.Fatalf("%v", o)
	}
	if got := types(e.events(id)); got != "SupplierOrderCreated,SupplierOrderUnderReview,SupplierOrderFailed" {
		t.Fatalf("events %s", got)
	}
}

func TestProcessingCompletesLater(t *testing.T) {
	e := setup(t)
	_, id := e.submit("0004")
	e.dispatch()
	if o := e.get(id); o["status"] != "processing" {
		t.Fatalf("%v", o)
	}
	e.advance(11 * time.Second)
	e.pollDue()
	if o := e.get(id); o["status"] != "processing" {
		t.Fatalf("completed too early: %v", o)
	}
	e.advance(30 * time.Second)
	e.pollDue()
	if o := e.get(id); o["status"] != "succeeded" {
		t.Fatalf("%v", o)
	}
}

// "Not found" at the supplier becomes a failure only after 3 answers over
// at least 10 minutes.
func TestNotFoundNeedsRepeatedAnswersOverTime(t *testing.T) {
	e := setup(t)
	_, id := e.submit("0007")
	e.dispatch()
	polls := 0
	for i := 0; i < 20 && e.get(id)["status"] != "failed"; i++ {
		e.advance(time.Minute)
		polls += e.pollDue()
		a := attempts(e.get(id))[0]
		if a["status"] == "failed" && time.Duration(e.clock.Load()) < 10*time.Minute {
			t.Fatalf("declared failed after %s", time.Duration(e.clock.Load()))
		}
	}
	o := e.get(id)
	if o["status"] != "failed" || polls < 3 {
		t.Fatalf("status %v after %d polls", o["status"], polls)
	}
}

// Outcome unknown for a day: escalated, still never re-sent or refunded.
func TestUnknownEscalatedNotRefunded(t *testing.T) {
	e := setup(t)
	order, id := e.submit("0005")
	e.dispatch()
	for range 40 {
		e.advance(time.Hour)
		e.pollDue()
	}
	a := attempts(e.get(id))
	if len(a) != 1 || a[0]["status"] != "processing" || a[0]["escalated_at"] == nil {
		t.Fatalf("%v", a)
	}
	if got := types(e.events(id)); got != "SupplierOrderCreated" {
		t.Fatalf("events %s", got)
	}
	if n := e.sentToSupplier(order); n != 1 {
		t.Fatalf("%d top-ups", n)
	}
}

// The process dies after marking the request "sent", before calling the
// supplier. On restart the request is resolved by status queries, not sent.
func TestCrashAfterMarkingSentNeverSendsTwice(t *testing.T) {
	e := setup(t)
	order, id := e.submit("5555")
	repo := postgres.New(e.pool)
	claimed, err := repo.ClaimPending(context.Background(), time.Now().UTC().Add(time.Duration(e.clock.Load())), 10)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("claim: %v %d", err, len(claimed))
	}
	// "Restart": the dispatcher finds nothing to send.
	e.dispatch()
	if n := e.sentToSupplier(order); n != 0 {
		t.Fatalf("request sent again after restart (%d)", n)
	}
	if o := e.get(id); o["status"] != "accepted" && o["status"] != "processing" {
		t.Fatalf("%v", o)
	}
	for i := 0; i < 30 && e.get(id)["status"] != "failed"; i++ {
		e.advance(time.Minute)
		e.pollDue()
	}
	a := attempts(e.get(id))[0]
	if a["status"] != "failed" || a["not_sent"] != false {
		t.Fatalf("%v", a)
	}
}

// Supplier down: requests fail as "not sent" (nothing to refund twice),
// the breaker opens and new orders go to the next supplier.
func TestSupplierDownBreakerAndFallbackForNewOrders(t *testing.T) {
	e := setup(t)
	e.down.Store(true)
	for range 3 {
		_, id := e.submit("5555")
		e.dispatch()
		a := attempts(e.get(id))[0]
		if a["status"] != "failed" || a["not_sent"] != true {
			t.Fatalf("%v", a)
		}
	}
	e.svc.CheckHealth(context.Background())
	_, id := e.submit("5555")
	if p := e.get(id)["provider_code"]; p != "mock2" {
		t.Fatalf("new order went to %v while mock is down", p)
	}
	h := e.json("GET", "/internal/v1/providers/health", e.adminTok, nil)
	for _, it := range h.body["items"].([]any) {
		m := it.(map[string]any)
		if m["provider_code"] == "mock" && (m["healthy"] != false || m["circuit_state"] != "open") {
			t.Fatalf("health %v", m)
		}
	}
}

// ---- callbacks -------------------------------------------------------------------

func TestAttackForgedCallback(t *testing.T) {
	e := setup(t)
	_, id := e.submit("0005") // stays processing at the supplier
	e.dispatch()
	ref := attempts(e.get(id))[0]["request_ref"].(string)
	body := []byte(`{"request_ref":"` + ref + `","status":"failed"}`)
	// Unsigned and wrongly signed: refused and stored.
	if r := e.send("POST", "/api/v1/providers/mock/callbacks", "", body); r.code != 403 || r.errCode() != app.CodeInvalidSignature {
		t.Fatalf("unsigned: %d %v", r.code, r.body)
	}
	if r := e.send("POST", "/api/v1/providers/mock/callbacks", "", body, header(mockprovider.SignatureHeader, strings.Repeat("ab", 32))); r.code != 403 {
		t.Fatalf("bad signature: %d", r.code)
	}
	// Validly signed but lying ("failed"): only triggers a status query; the
	// supplier says processing, so nothing changes.
	if r := e.send("POST", "/api/v1/providers/mock/callbacks", "", body, header(mockprovider.SignatureHeader, e.mock.Sign(body))); r.code != 200 {
		t.Fatalf("signed: %d %v", r.code, r.body)
	}
	if o := e.get(id); o["status"] != "processing" {
		t.Fatalf("callback decided the outcome: %v", o)
	}
	var bad, good int
	_ = e.pool.QueryRow(context.Background(), `SELECT count(*) FILTER (WHERE NOT signature_valid), count(*) FILTER (WHERE signature_valid)
		FROM provider_callbacks WHERE request_ref = $1`, ref).Scan(&bad, &good)
	if bad != 2 || good != 1 {
		t.Fatalf("stored callbacks: %d bad, %d good", bad, good)
	}
	if r := e.send("POST", "/api/v1/providers/nope/callbacks", "", body); r.code != 404 {
		t.Fatalf("unknown supplier: %d", r.code)
	}
	if r := e.send("POST", "/api/v1/providers/mock/callbacks", "", []byte(`not json`)); r.code != 400 {
		t.Fatalf("malformed: %d", r.code)
	}
	if got := types(e.events(id)); got != "SupplierOrderCreated" {
		t.Fatalf("events %s", got)
	}
}

func TestSignedCallbackSpeedsUpResolution(t *testing.T) {
	e := setup(t)
	_, id := e.submit("0002") // executed, answer lost
	e.dispatch()
	ref := attempts(e.get(id))[0]["request_ref"].(string)
	body := []byte(`{"request_ref":"` + ref + `","status":"succeeded"}`)
	if r := e.send("POST", "/api/v1/providers/mock/callbacks", "", body, header(mockprovider.SignatureHeader, e.mock.Sign(body))); r.code != 200 {
		t.Fatalf("%d %v", r.code, r.body)
	}
	if o := e.get(id); o["status"] != "succeeded" {
		t.Fatalf("%v", o)
	}
}

// ---- 5. reconciliation -----------------------------------------------------------

func TestReconciliationFindsEveryDifference(t *testing.T) {
	e := setup(t)
	ok, okID := e.submit("5555")
	_, reviewID := e.submit("0006")
	_, openID := e.submit("0005")
	lost, lostID := e.submit("0007")
	e.dispatch()
	// 0007 is declared failed after the not-found rule.
	for i := 0; i < 30 && e.get(lostID)["status"] != "failed"; i++ {
		e.advance(time.Minute)
		e.pollDue()
	}
	// Later the supplier's books change: the "failed" top-up shows up as
	// executed (worst case: a refund would pay twice), and a success is
	// reversed by the supplier.
	ctx := context.Background()
	if _, err := e.pool.Exec(ctx, `INSERT INTO mockprov.orders (provider_code, request_ref, msisdn, sku, face_amount,
		face_currency, delivered_amount, status, reference, complete_at, created_at)
		VALUES ('mock', $1, '+93790000007', 'ROSHAN-AIRTIME-100', 10000, 'AFN', 10000, 'succeeded', 'MP-LATE', now(), now())`,
		"TP-"+lost.String()+"-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(ctx, `UPDATE mockprov.orders SET status = 'failed', delivered_amount = 0 WHERE request_ref = $1`,
		"TP-"+ok.String()+"-1"); err != nil {
		t.Fatal(err)
	}
	from := time.Now().UTC().Add(-time.Hour)
	to := time.Now().UTC().Add(time.Duration(e.clock.Load()) + time.Hour)
	if r := e.json("POST", "/internal/v1/providers/reconciliation/run", e.orderTok,
		map[string]any{"from": from, "to": to, "admin_id": "x"}); r.code != 403 {
		t.Fatalf("order-service may not run reconciliation: %d", r.code)
	}
	r := e.json("POST", "/internal/v1/providers/reconciliation/run", e.adminTok,
		map[string]any{"from": from, "to": to, "admin_id": "fin-1"})
	if r.code != 200 || r.body["checked"].(float64) != 4 || r.body["mismatches"].(float64) != 4 {
		t.Fatalf("run: %d %v", r.code, r.body)
	}
	runID := int(r.body["id"].(float64))
	m := e.json("GET", fmt.Sprintf("/internal/v1/providers/reconciliation/runs/%d/mismatches", runID), e.adminTok, nil)
	kinds := map[string]string{}
	for _, it := range m.body["items"].([]any) {
		x := it.(map[string]any)
		kinds[x["kind"].(string)] = x["request_ref"].(string)
	}
	want := map[string]string{
		app.KindStatus: "TP-" + ok.String() + "-1", app.KindReview: "", app.KindUnresolved: "", app.KindPhantom: "TP-" + lost.String() + "-1",
	}
	for k, ref := range want {
		got, found := kinds[k]
		if !found || (ref != "" && got != ref) {
			t.Fatalf("kind %s: got %v (all %v)", k, got, kinds)
		}
	}
	_ = okID
	_ = reviewID
	_ = openID
	// Mismatches are append-only, even for the service's own database user.
	if _, err := e.pool.Exec(ctx, `UPDATE reconciliation_mismatches SET kind = 'ok'`); err == nil {
		t.Fatal("mismatch rows could be changed")
	}
	if _, err := e.pool.Exec(ctx, `DELETE FROM reconciliation_mismatches`); err == nil {
		t.Fatal("mismatch rows could be deleted")
	}
	// One nightly run per day, even with several replicas.
	day := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
	if _, err := e.svc.Reconcile(ctx, day, day.AddDate(0, 0, 1), "schedule", "system"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Reconcile(ctx, day, day.AddDate(0, 0, 1), "schedule", "system"); !errors.Is(err, app.ErrDuplicate) {
		t.Fatalf("second nightly run: %v", err)
	}
	if runs := e.json("GET", "/internal/v1/providers/reconciliation/runs", e.adminTok, nil); len(runs.body["items"].([]any)) != 2 {
		t.Fatalf("runs %v", runs.body)
	}
}

// ---- access ---------------------------------------------------------------------

func TestLeastPrivilege(t *testing.T) {
	e := setup(t)
	reader := e.token("admin-panel", "providers:read")
	b := e.body(uuid.New(), number("5555"))
	if r := e.json("POST", "/internal/v1/providers/orders", reader, b, key(uuid.NewString())); r.code != 403 {
		t.Fatalf("read scope submitted: %d", r.code)
	}
	if r := e.json("POST", "/internal/v1/providers/orders", "", b, key(uuid.NewString())); r.code != 401 {
		t.Fatalf("anonymous submitted: %d", r.code)
	}
	_, id := e.submit("5555")
	if r := e.json("POST", "/internal/v1/providers/orders/"+id+"/recheck", e.orderTok, nil); r.code != 403 {
		t.Fatalf("recheck without admin: %d", r.code)
	}
	if r := e.json("GET", "/internal/v1/providers/orders/"+id, reader, nil); r.code != 200 {
		t.Fatalf("read: %d", r.code)
	}
	if r := e.json("POST", "/internal/v1/providers/orders/"+id+"/recheck", e.adminTok, nil); r.code != 200 {
		t.Fatalf("recheck: %d %v", r.code, r.body)
	}
}

// Reconciliation reads supplier orders page by page; numbers never leave.
func TestListForReconciliation(t *testing.T) {
	e := setup(t)
	from := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
	want := map[string]bool{}
	for _, s := range []string{"6101", "6102", "6103"} {
		_, id := e.submit(s)
		want[id] = true
	}
	to := time.Now().Add(time.Minute).UTC().Format(time.RFC3339)
	got := map[string]bool{}
	cursor := ""
	for pages := 0; ; pages++ {
		if pages > 3 {
			t.Fatal("paging does not end")
		}
		path := "/internal/v1/providers/orders?limit=2&created_from=" + from + "&created_to=" + to
		if cursor != "" {
			path += "&cursor=" + cursor
		}
		r := e.json("GET", path, e.token("order-service", "providers:read"), nil)
		if r.code != 200 {
			t.Fatalf("list: %d %v", r.code, r.body)
		}
		raw, _ := json.Marshal(r.body)
		if strings.Contains(string(raw), "+937") {
			t.Fatalf("recipient number leaked: %s", raw)
		}
		for _, it := range r.body["items"].([]any) {
			got[it.(map[string]any)["id"].(string)] = true
		}
		next, _ := r.body["next_cursor"].(string)
		if next == "" {
			break
		}
		cursor = next
	}
	for id := range want {
		if !got[id] {
			t.Fatalf("order %s missing from listing %v", id, got)
		}
	}
	if r := e.json("GET", "/internal/v1/providers/orders?created_from="+to+"&created_to="+from, e.orderTok, nil); r.code != 400 {
		t.Fatalf("reversed window: %d", r.code)
	}
}
