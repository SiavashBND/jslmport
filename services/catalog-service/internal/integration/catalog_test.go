//go:build integration

// Package integration runs catalog-service over HTTP against real PostgreSQL
// and Redis (testcontainers) and validates every response against
// contracts/openapi/catalog-service.yaml.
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
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	httpadapter "github.com/siavashbnd/jslmport/services/catalog-service/internal/adapters/http"
	"github.com/siavashbnd/jslmport/services/catalog-service/internal/adapters/postgres"
	"github.com/siavashbnd/jslmport/services/catalog-service/internal/adapters/rediscache"
	"github.com/siavashbnd/jslmport/services/catalog-service/internal/app"
	"github.com/siavashbnd/jslmport/services/catalog-service/migrations"
	"github.com/siavashbnd/jslmport/shared/go/auth"
	"github.com/siavashbnd/jslmport/shared/go/contracttest"
	"github.com/siavashbnd/jslmport/shared/go/migrator"
	"github.com/siavashbnd/jslmport/shared/go/server"
	"github.com/siavashbnd/jslmport/shared/go/testinfra"
)

type env struct {
	t        *testing.T
	srv      *httptest.Server
	pool     *pgxpool.Pool
	key      *rsa.PrivateKey
	contract *contracttest.Contract
}

func setup(t *testing.T) *env {
	t.Helper()
	dsn := testinfra.PostgresDSN(t)
	for _, step := range []func() error{
		func() error { return migrator.Up(migrations.FS, dsn) },
		func() error { return migrator.Down(migrations.FS, dsn, 2) }, // migrations must be reversible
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
	rdb := redis.NewClient(&redis.Options{Addr: testinfra.Redis(t)})

	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := &httpadapter.Handler{
		Svc:      &app.Service{Repo: postgres.New(pool), Cache: &rediscache.Cache{Client: rdb}, Log: log},
		Verifier: &auth.Verifier{Keys: auth.StaticKeySet{"k1": &key.PublicKey}, Issuer: "iss", Audience: "aud"},
	}
	router := server.NewRouter(log, nil)
	h.Routes(router)
	srv := httptest.NewServer(router)
	t.Cleanup(srv.Close)
	return &env{t: t, srv: srv, pool: pool, key: key, contract: contracttest.Load(t, "catalog-service.yaml")}
}

func (e *env) token(typ string, scopes ...string) string {
	now := time.Now()
	c := auth.Claims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer: "iss", Subject: "svc:test", Audience: jwt.ClaimStrings{"aud"},
			IssuedAt: jwt.NewNumericDate(now), ExpiresAt: jwt.NewNumericDate(now.Add(time.Minute)),
		},
		Type: typ, Scope: scopes,
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, c)
	tok.Header["kid"] = "k1"
	s, err := tok.SignedString(e.key)
	if err != nil {
		e.t.Fatal(err)
	}
	return s
}

type resp struct {
	code int
	body map[string]any
	hdr  http.Header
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
	out := resp{code: res.StatusCode, hdr: res.Header}
	_ = json.Unmarshal(raw, &out.body)
	e.contract.Check(e.t, req, res, raw)
	return out
}

func list(r resp, field string) []any { v, _ := r.body[field].([]any); return v }

func str(v any, k string) string { m, _ := v.(map[string]any); s, _ := m[k].(string); return s }

// refs returns operator code -> id and category slug -> id.
func (e *env) refs() (map[string]string, map[string]string) {
	ops, cats := map[string]string{}, map[string]string{}
	for _, o := range list(e.call("GET", "/api/v1/catalog/operators?country=AF", "", nil), "items") {
		ops[str(o, "code")] = str(o, "id")
	}
	for _, c := range list(e.call("GET", "/api/v1/catalog/categories", "", nil), "items") {
		cats[str(c, "slug")] = str(c, "id")
		if str(c, "name_ps") == "" {
			e.t.Errorf("category %s has no Pashto name", str(c, "slug"))
		}
		if str(c, "slug") == "data-bundles" && str(c, "name_ps") != "د انټرنېټ پېکېجونه" {
			e.t.Errorf("data-bundles Pashto name %q: review of 2026-12 not applied", str(c, "name_ps"))
		}
	}
	return ops, cats
}

func product(code, opID, catID, typ string, amount int64, dataMB any, status string) map[string]any {
	p := map[string]any{
		"code": code, "operator_id": opID, "category_id": catID, "type": typ,
		"name_fa": "بسته " + code, "name_prs": "بسته " + code, "name_ps": "بسته " + code, "name_en": "Pack " + code,
		"face_value": map[string]any{"amount": amount, "currency": "AFN"},
	}
	if dataMB != nil {
		p["data_mb"], p["validity_days"] = dataMB, 30
	}
	if status != "" {
		p["status"] = status
	}
	return p
}

func TestCatalogFlow(t *testing.T) {
	e := setup(t)
	write := e.token(auth.TypeService, "catalog:write")
	ops, cats := e.refs()
	if len(ops) != 5 || cats["airtime"] == "" || cats["data-bundles"] == "" {
		t.Fatalf("reference data: ops=%v cats=%v", ops, cats)
	}

	// Operator detection from prefix, in any common format.
	for in, want := range map[string]string{"+93791234567": "ROSHAN", "0701234567": "AWCC", "۰۷۸۱۲۳۴۵۶۷": "ETISALAT"} {
		r := e.call("GET", "/api/v1/catalog/operators/detect?msisdn="+urlq(in), "", nil)
		if r.code != 200 || r.body["code"] != want {
			t.Errorf("detect %s: %d %v", in, r.code, r.body)
		}
	}
	r := e.call("GET", "/api/v1/catalog/operators/detect?msisdn=%2B93751234567", "", nil)
	if errObj, _ := r.body["error"].(map[string]any); r.code != 422 || errObj["code"] != app.CodeOperatorNotDetected {
		t.Errorf("unknown prefix: %d %v", r.code, r.body)
	}
	if r := e.call("GET", "/api/v1/catalog/operators/detect?msisdn=%2B989121234567", "", nil); r.code != 400 {
		t.Errorf("Iranian number as recipient: %d", r.code)
	}

	// Internal writes need a service token with the right scope.
	p := product("ROSHAN-AIRTIME-100", ops["ROSHAN"], cats["airtime"], "airtime", 10000, nil, "published")
	if r := e.call("POST", "/internal/v1/catalog/products", "", p); r.code != 401 {
		t.Fatalf("no token: %d", r.code)
	}
	if r := e.call("POST", "/internal/v1/catalog/products", e.token(auth.TypeService, "catalog:read"), p); r.code != 403 {
		t.Fatalf("read scope: %d", r.code)
	}
	if r := e.call("POST", "/internal/v1/catalog/products", e.token(auth.TypeAccess), p); r.code != 401 {
		t.Fatalf("user token: %d", r.code)
	}
	r = e.call("POST", "/internal/v1/catalog/products", write, p)
	if r.code != 201 || r.body["status"] != "published" || r.body["operator_code"] != "ROSHAN" || r.body["name_ps"] != "بسته ROSHAN-AIRTIME-100" {
		t.Fatalf("create: %d %v", r.code, r.body)
	}
	airtimeID := r.body["id"].(string)
	if r := e.call("POST", "/internal/v1/catalog/products", write, p); r.code != 409 {
		t.Fatalf("duplicate code: %d", r.code)
	}

	// Validation and references.
	bad := product("ROSHAN-DATA-X", ops["ROSHAN"], cats["data-bundles"], "data_bundle", 5000, nil, "")
	if r := e.call("POST", "/internal/v1/catalog/products", write, bad); r.code != 400 {
		t.Fatalf("bundle without data: %d %v", r.code, r.body)
	}
	wrongCur := product("ROSHAN-AIRTIME-IRR", ops["ROSHAN"], cats["airtime"], "airtime", 10000, nil, "")
	wrongCur["face_value"] = map[string]any{"amount": 10000, "currency": "IRR"}
	if r := e.call("POST", "/internal/v1/catalog/products", write, wrongCur); r.code != 400 {
		t.Fatalf("wrong currency: %d", r.code)
	}
	ghost := product("GHOST-1", "00000000-0000-4000-8000-000000000001", cats["airtime"], "airtime", 100, nil, "")
	if r := e.call("POST", "/internal/v1/catalog/products", write, ghost); r.code != 422 {
		t.Fatalf("unknown operator: %d", r.code)
	}

	// Several published bundles; drafts stay hidden from the public.
	for i, mb := range []int{500, 1024, 3072, 10240} {
		code := fmt.Sprintf("ROSHAN-DATA-%dMB", mb)
		if r := e.call("POST", "/internal/v1/catalog/products", write,
			product(code, ops["ROSHAN"], cats["data-bundles"], "data_bundle", int64(5000*(i+1)), mb, "published")); r.code != 201 {
			t.Fatalf("create %s: %d %v", code, r.code, r.body)
		}
	}
	draft := e.call("POST", "/internal/v1/catalog/products", write,
		product("AWCC-DATA-1GB", ops["AWCC"], cats["data-bundles"], "data_bundle", 9000, 1024, ""))
	draftID := draft.body["id"].(string)
	if r := e.call("GET", "/api/v1/catalog/products/"+draftID, "", nil); r.code != 404 {
		t.Fatalf("draft visible publicly: %d", r.code)
	}
	if r := e.call("GET", "/internal/v1/catalog/products/"+draftID, e.token(auth.TypeService, "catalog:read"), nil); r.code != 200 {
		t.Fatalf("internal get draft: %d", r.code)
	}

	// Cursor pagination, ordered by price, walks every published Roshan bundle once.
	var seen []float64
	cursor := ""
	for page := 0; page < 5; page++ {
		r := e.call("GET", "/api/v1/catalog/products?operator=roshan&type=data_bundle&limit=3&cursor="+cursor, "", nil)
		if r.code != 200 {
			t.Fatalf("list: %d %v", r.code, r.body)
		}
		for _, it := range list(r, "items") {
			seen = append(seen, it.(map[string]any)["face_value"].(map[string]any)["amount"].(float64))
		}
		next, _ := r.body["next_cursor"].(string)
		if next == "" {
			break
		}
		cursor = next
	}
	if len(seen) != 4 || seen[0] != 5000 || seen[3] != 20000 {
		t.Fatalf("pagination: %v", seen)
	}
	if r := e.call("GET", "/api/v1/catalog/products?cursor=%21%21", "", nil); r.code != 400 {
		t.Fatalf("bad cursor: %d", r.code)
	}

	// Publishing the draft invalidates the cached listing immediately.
	before := len(list(e.call("GET", "/api/v1/catalog/products?operator=AWCC", "", nil), "items"))
	pub := product("AWCC-DATA-1GB", ops["AWCC"], cats["data-bundles"], "data_bundle", 9000, 1024, "published")
	if r := e.call("PUT", "/internal/v1/catalog/products/"+draftID, write, pub); r.code != 200 || r.body["status"] != "published" {
		t.Fatalf("publish: %d %v", r.code, r.body)
	}
	after := len(list(e.call("GET", "/api/v1/catalog/products?operator=AWCC", "", nil), "items"))
	if before != 0 || after != 1 {
		t.Fatalf("cache not invalidated: before=%d after=%d", before, after)
	}

	// Lifecycle: published -> draft is not allowed.
	pub["status"] = "draft"
	if r := e.call("PUT", "/internal/v1/catalog/products/"+draftID, write, pub); r.code != 409 {
		t.Fatalf("published->draft: %d %v", r.code, r.body)
	}

	// Provider mappings (reference data for provider-engine).
	maps := map[string]any{"items": []any{
		map[string]any{"provider_code": "mock", "provider_sku": "R-100", "priority": 10, "active": true},
		map[string]any{"provider_code": "mock2", "provider_sku": "R100", "priority": 5, "active": true},
	}}
	r = e.call("PUT", "/internal/v1/catalog/products/"+airtimeID+"/providers", write, maps)
	if items := list(r, "items"); r.code != 200 || len(items) != 2 || str(items[0], "provider_code") != "mock2" {
		t.Fatalf("mappings: %d %v", r.code, r.body)
	}
	r = e.call("GET", "/internal/v1/catalog/products/"+airtimeID+"/providers", e.token(auth.TypeService, "admin"), nil)
	if r.code != 200 || len(list(r, "items")) != 2 {
		t.Fatalf("get mappings: %d", r.code)
	}
}

func TestConcurrentStatusChanges(t *testing.T) {
	e := setup(t)
	write := e.token(auth.TypeService, "catalog:write")
	ops, cats := e.refs()
	r := e.call("POST", "/internal/v1/catalog/products", write, product("MTN-AIRTIME-50", ops["MTN"], cats["airtime"], "airtime", 5000, nil, ""))
	id := r.body["id"].(string)

	// Ten concurrent updates serialize on the row lock: every one applies
	// and the version counts them all.
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			p := product("MTN-AIRTIME-50", ops["MTN"], cats["airtime"], "airtime", int64(5000+i), nil, "")
			if r := e.call("PUT", "/internal/v1/catalog/products/"+id, write, p); r.code != 200 {
				t.Errorf("update %d: %d", i, r.code)
			}
		}(i)
	}
	wg.Wait()
	var version int
	if err := e.pool.QueryRow(context.Background(), `SELECT version FROM products WHERE id = $1`, id).Scan(&version); err != nil || version != 11 {
		t.Fatalf("version = %d, %v", version, err)
	}
}

func urlq(s string) string {
	var b bytes.Buffer
	for _, c := range []byte(s) {
		if (c >= '0' && c <= '9') || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}
