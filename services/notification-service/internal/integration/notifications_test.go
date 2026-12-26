//go:build integration

// Package integration runs notification-service against a real Postgres (and
// RabbitMQ for the queue bindings), with order-service and identity-service
// stubbed over HTTP.
package integration

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/siavashbnd/jslmport/services/notification-service/internal/adapters/clients"
	eventsadapter "github.com/siavashbnd/jslmport/services/notification-service/internal/adapters/events"
	httpadapter "github.com/siavashbnd/jslmport/services/notification-service/internal/adapters/http"
	"github.com/siavashbnd/jslmport/services/notification-service/internal/adapters/postgres"
	"github.com/siavashbnd/jslmport/services/notification-service/internal/adapters/sms"
	"github.com/siavashbnd/jslmport/services/notification-service/internal/app"
	"github.com/siavashbnd/jslmport/services/notification-service/internal/templates"
	"github.com/siavashbnd/jslmport/services/notification-service/migrations"
	"github.com/siavashbnd/jslmport/shared/go/auth"
	"github.com/siavashbnd/jslmport/shared/go/contracttest"
	"github.com/siavashbnd/jslmport/shared/go/events"
	"github.com/siavashbnd/jslmport/shared/go/httpclient"
	"github.com/siavashbnd/jslmport/shared/go/migrator"
	"github.com/siavashbnd/jslmport/shared/go/outbox"
	"github.com/siavashbnd/jslmport/shared/go/pgxutil"
	"github.com/siavashbnd/jslmport/shared/go/rabbitmq"
	"github.com/siavashbnd/jslmport/shared/go/retry"
	"github.com/siavashbnd/jslmport/shared/go/server"
	"github.com/siavashbnd/jslmport/shared/go/testinfra"
)

const svcToken = "notification-service-token"

// ---- stubs ------------------------------------------------------------------

// peers stubs order-service and identity-service. Both refuse any token but
// notification-service's.
type peers struct {
	mu       sync.Mutex
	orders   map[uuid.UUID]map[string]any
	contacts map[uuid.UUID]map[string]any
	down     map[string]bool // "orders", "identity"
	calls    map[string]int
}

func newPeers() *peers {
	return &peers{orders: map[uuid.UUID]map[string]any{}, contacts: map[uuid.UUID]map[string]any{}, down: map[string]bool{}, calls: map[string]int{}}
}

func (p *peers) handler() http.Handler {
	r := chi.NewRouter()
	serve := func(kind string, get func(uuid.UUID) (map[string]any, bool)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			p.mu.Lock()
			defer p.mu.Unlock()
			p.calls[kind]++
			if r.Header.Get("Authorization") != "Bearer "+svcToken {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if p.down[kind] {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			id, _ := uuid.Parse(chi.URLParam(r, "id"))
			v, ok := get(id)
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":{"code":"NOT_FOUND","message":"not found"}}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(v)
		}
	}
	r.Get("/internal/v1/orders/{id}", serve("orders", func(id uuid.UUID) (map[string]any, bool) { v, ok := p.orders[id]; return v, ok }))
	r.Get("/internal/v1/users/{id}/contact", serve("identity", func(id uuid.UUID) (map[string]any, bool) { v, ok := p.contacts[id]; return v, ok }))
	return r
}

func (p *peers) set(f func()) { p.mu.Lock(); f(); p.mu.Unlock() }

type staticTokens struct{}

func (staticTokens) Token(context.Context) (string, error) { return svcToken, nil }
func (staticTokens) Invalidate()                           {}

// ---- environment ------------------------------------------------------------

type env struct {
	t        *testing.T
	pool     *pgxpool.Pool
	svc      *app.Service
	sms      *sms.Mock
	peers    *peers
	now      time.Time
	srv      *httptest.Server
	key      *rsa.PrivateKey
	contract *contracttest.Contract
}

func setup(t *testing.T) *env {
	t.Helper()
	dsn := testinfra.PostgresDSN(t)
	for _, step := range []func() error{
		func() error { return migrator.Up(migrations.FS, dsn) },
		func() error { return migrator.Down(migrations.FS, dsn, 1) }, // reversible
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
	p := newPeers()
	peerSrv := httptest.NewServer(p.handler())
	t.Cleanup(peerSrv.Close)
	tpls, err := templates.Load("")
	if err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, pool: pool, peers: p, sms: sms.NewMock(), now: time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)}
	hc := httpclient.New(httpclient.Options{Timeout: 2 * time.Second, Retry: retry.Policy{BaseDelay: time.Millisecond}})
	e.svc = &app.Service{
		Repo:      postgres.New(pool),
		Orders:    &clients.Orders{BaseURL: peerSrv.URL, HTTP: hc, Tokens: staticTokens{}},
		Contacts:  &clients.Identity{BaseURL: peerSrv.URL, HTTP: hc, Tokens: staticTokens{}},
		Sender:    e.sms,
		Templates: tpls,
		Log:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now:       func() time.Time { return e.now },
		// As in production: SMS only in English (decision of 2026-12).
		SMSLanguages: []string{"en"},
		// Defaults otherwise: 10 minutes under review, 8 attempts, 24h max age.
	}
	e.key, _ = rsa.GenerateKey(rand.Reader, 2048)
	h := &httpadapter.Handler{Svc: e.svc, DevInbox: e.sms,
		Verifier: &auth.Verifier{Keys: auth.StaticKeySet{"k1": &e.key.PublicKey}, Issuer: "iss", Audience: "aud"}}
	router := server.NewRouter(slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	h.Routes(router)
	e.srv = httptest.NewServer(router)
	t.Cleanup(e.srv.Close)
	e.contract = contracttest.Load(t, "notification-service.yaml")
	return e
}

// buyer registers a user with identity and an order with order-service.
type buyer struct {
	user, order uuid.UUID
	phone       string
}

func (e *env) buyer(lang, status string, payIRR int64) buyer {
	b := buyer{user: uuid.New(), order: uuid.New(), phone: "+98912" + nextDigits()}
	e.peers.set(func() {
		e.peers.contacts[b.user] = map[string]any{"user_id": b.user, "phone": b.phone, "language": lang, "sms_enabled": true, "status": "active"}
		e.peers.orders[b.order] = map[string]any{
			"id": b.order, "order_no": "ORD-20261219-000123", "user_id": b.user, "status": status,
			"recipient_msisdn": "+93799123456", "pay_amount": map[string]any{"amount": payIRR, "currency": "IRR"},
			"under_review": false, "review": map[string]any{"held_reason": nil, "supplier_review": nil},
			"product_snapshot": map[string]any{"name_fa": "شارژ 100 افغانی", "name_prs": "کریدت 100 افغانی",
				"name_ps": "100 افغانۍ کرېډیټ", "name_en": "100 AFN airtime"},
		}
	})
	return b
}

var phoneSeq atomic.Int64

// nextDigits gives each buyer a distinct 7-digit number (never …9990/…9991,
// which the mock SMS provider treats as failing).
func nextDigits() string { return strconv.FormatInt(1_000_000+phoneSeq.Add(1), 10) }

func (e *env) order(b buyer, f func(o map[string]any)) {
	e.peers.set(func() { f(e.peers.orders[b.order]) })
}

func (e *env) contact(b buyer, f func(c map[string]any)) {
	e.peers.set(func() { f(e.peers.contacts[b.user]) })
}

func envelope(t *testing.T, producer, typ string, payload map[string]any) events.Envelope {
	t.Helper()
	env, err := events.New(context.Background(), producer, typ, 1, uuid.NewString(), payload)
	if err != nil {
		t.Fatal(err)
	}
	return env
}

func money(irr int64) map[string]any { return map[string]any{"amount": irr, "currency": "IRR"} }

// deliver hands an event to the consumer handler exactly like the RabbitMQ
// consumer (one transaction with processed_events).
func (e *env) deliver(env events.Envelope) (duplicate bool, err error) {
	e.t.Helper()
	h := eventsadapter.Handler(e.svc)
	ctx := context.Background()
	err = pgxutil.WithTx(ctx, e.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `INSERT INTO processed_events (event_id, event_type, consumer) VALUES ($1, $2, 'test')
			ON CONFLICT DO NOTHING`, env.EventID, env.EventType)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			duplicate = true
			return nil
		}
		return h(pgxutil.ContextWithTx(ctx, tx), tx, env)
	})
	return duplicate, err
}

func (e *env) mustDeliver(env events.Envelope) {
	e.t.Helper()
	if _, err := e.deliver(env); err != nil {
		e.t.Fatalf("%s: %v", env.EventType, err)
	}
}

func (e *env) send() int {
	e.t.Helper()
	n, err := e.svc.SendDue(context.Background(), 100)
	if err != nil {
		e.t.Fatal(err)
	}
	return n
}

type row struct {
	status, skip, lang, lastErr string
	parts, attempts             int
}

func (e *env) row(order uuid.UUID, template string) row {
	e.t.Helper()
	var r row
	err := e.pool.QueryRow(context.Background(), `SELECT status, skip_reason, language, last_error, parts, attempts
		FROM notifications WHERE order_id = $1 AND template = $2`, order, template).
		Scan(&r.status, &r.skip, &r.lang, &r.lastErr, &r.parts, &r.attempts)
	if err != nil {
		e.t.Fatalf("%s/%s: %v", order, template, err)
	}
	return r
}

func (e *env) inbox(b buyer) []sms.Message { return e.sms.Inbox(b.phone) }

func paySucceeded(b buyer, irr int64) map[string]any {
	return map[string]any{"payment_id": uuid.NewString(), "order_id": b.order, "user_id": b.user, "amount": money(irr),
		"gateway": "mock", "gateway_reference": "GW-1", "verified_at": "2026-12-19T10:00:00Z"}
}

// ---- tests ------------------------------------------------------------------

// Default: every buyer gets the SMS in English, whatever the app language,
// in one part, with the short order reference.
func TestEnglishOnlyByDefault(t *testing.T) {
	e := setup(t)
	for _, lang := range []string{"fa", "prs", "ps", "en", ""} {
		b := e.buyer(lang, "Paid", 12_500_000)
		e.mustDeliver(envelope(t, "payment-service", "PaymentSucceeded", paySucceeded(b, 12_500_000)))
		if e.send() != 1 {
			t.Fatalf("%q: payment SMS not sent", lang)
		}
		in := e.inbox(b)
		want := "Paid 1,250,000 toman for order #123. Top-up to +93799***3456 is on its way."
		if len(in) != 1 || in[0].Text != want {
			t.Fatalf("%q: got %v\nwant %q", lang, in, want)
		}
		if r := e.row(b.order, "payment_succeeded"); r.status != "sent" || r.lang != "en" || r.parts != 1 {
			t.Errorf("%q: row %+v", lang, r)
		}
	}
}

// The whole happy path, once per language, with all four SMS languages
// switched on (the infrastructure is kept for later): the right text, in the
// right language, to the buyer's number, with the masked recipient and the
// amount in toman, exactly once.
func TestMultilingualSMSCanBeSwitchedOn(t *testing.T) {
	e := setup(t)
	e.svc.SMSLanguages = []string{"fa", "prs", "ps", "en"}
	want := map[string][]string{
		"fa":  {"پرداخت سفارش 123 به مبلغ 1,250,000 تومان انجام شد", "شارژ 100 افغانی برای +93799***3456 با موفقیت انجام شد"},
		"prs": {"پرداخت فرمایش 123 به مبلغ 1,250,000 تومان انجام شد", "کریدت 100 افغانی برای +93799***3456 موفقانه ارسال شد"},
		"ps":  {"فرمایش 123: 1,250,000 تومان تادیه شول", "فرمایش 123 بشپړ شو: 100 افغانۍ کرېډیټ د +93799***3456 لپاره."},
		"en":  {"Paid 1,250,000 toman for order #123.", "Order #123: 100 AFN airtime sent to +93799***3456."},
	}
	for lang, texts := range want {
		b := e.buyer(lang, "Paid", 12_500_000)
		e.mustDeliver(envelope(t, "payment-service", "PaymentSucceeded", paySucceeded(b, 12_500_000)))
		if e.send() != 1 {
			t.Fatalf("%s: payment SMS not sent", lang)
		}
		e.order(b, func(o map[string]any) { o["status"] = "Completed" })
		done := envelope(t, "order-service", "OrderCompleted", map[string]any{"order_id": b.order, "order_no": "ORD-20261219-000123",
			"user_id": b.user, "recipient_msisdn": "+93799123456", "product_name_fa": "x", "product_name_en": "x", "pay_amount": money(12_500_000)})
		e.mustDeliver(done)
		e.send()
		in := e.inbox(b)
		if len(in) != 2 {
			t.Fatalf("%s: %d messages", lang, len(in))
		}
		for i, w := range texts {
			if !strings.Contains(in[i].Text, w) {
				t.Errorf("%s message %d:\n got %q\nwant %q", lang, i, in[i].Text, w)
			}
			if strings.Contains(in[i].Text, "+93799123456") {
				t.Errorf("%s: full recipient number in the SMS", lang)
			}
		}
		r := e.row(b.order, "order_completed")
		if r.status != "sent" || r.lang != lang || r.parts < 1 || r.attempts != 1 {
			t.Errorf("%s: row %+v", lang, r)
		}
		// Redelivery of the same event, and a second event of the same kind
		// for the same order: no second SMS.
		if dup, err := e.deliver(done); !dup || err != nil {
			t.Fatalf("redelivery: %v %v", dup, err)
		}
		e.mustDeliver(envelope(t, "order-service", "OrderCompleted", map[string]any{"order_id": b.order, "user_id": b.user}))
		e.send()
		if len(e.inbox(b)) != 2 {
			t.Errorf("%s: a duplicate SMS was sent", lang)
		}
	}
	// Nothing of the number or the text is stored.
	var n int
	_ = e.pool.QueryRow(context.Background(), `SELECT count(*) FROM notifications WHERE row_to_json(notifications)::text LIKE '%+98912%'`).Scan(&n)
	if n != 0 {
		t.Fatalf("%d rows carry a phone number", n)
	}
}

func TestFailureAndRefundMessages(t *testing.T) {
	e := setup(t)
	b := e.buyer("ps", "PaymentFailed", 12_500_000)
	e.mustDeliver(envelope(t, "payment-service", "PaymentFailed", map[string]any{"payment_id": uuid.NewString(), "order_id": b.order,
		"user_id": b.user, "amount": money(12_500_000), "gateway": "mock", "reason": "cancelled_by_user"}))
	e.send()
	if in := e.inbox(b); len(in) != 1 || in[0].Text != "Order #123: payment failed. Any money taken will be returned by your bank." {
		t.Fatalf("payment failed: %v", in)
	}

	b = e.buyer("fa", "RefundPending", 12_500_000)
	e.mustDeliver(envelope(t, "order-service", "RefundRequested", map[string]any{"refund_ref": "r", "order_id": b.order,
		"payment_id": uuid.NewString(), "user_id": b.user, "amount": money(12_500_000), "reason": "x", "actor": "system"}))
	e.send()
	e.order(b, func(o map[string]any) { o["status"] = "Refunded" })
	e.mustDeliver(envelope(t, "payment-service", "RefundCompleted", map[string]any{"refund_id": uuid.NewString(), "refund_ref": "r",
		"payment_id": uuid.NewString(), "order_id": b.order, "user_id": b.user, "amount": money(12_500_000), "completed_at": "2026-12-19T10:00:00Z"}))
	e.send()
	in := e.inbox(b)
	if len(in) != 2 || in[0].Text != "Order #123: top-up failed. 1,250,000 toman will be refunded." ||
		in[1].Text != "Order #123: 1,250,000 toman refunded." {
		t.Fatalf("refund texts: %v", in)
	}
}

// "Under review" waits: a supplier answer found within the delay means no SMS.
func TestUnderReviewIsDelayed(t *testing.T) {
	e := setup(t)
	review := func(b buyer, on bool) {
		e.order(b, func(o map[string]any) {
			if on {
				o["review"] = map[string]any{"held_reason": nil, "supplier_review": "unknown"}
			} else {
				o["review"] = map[string]any{"held_reason": nil, "supplier_review": nil}
			}
			o["under_review"] = on
		})
	}
	underReview := func(b buyer) events.Envelope {
		env := envelope(t, "provider-engine", "SupplierOrderUnderReview", map[string]any{"supplier_order_id": uuid.NewString(),
			"order_id": b.order, "provider_code": "mock", "reason": "timeout", "since": "2026-12-19T10:00:00Z"})
		env.OccurredAt = e.now
		return env
	}

	still := e.buyer("prs", "Processing", 12_500_000)
	review(still, true)
	resolved := e.buyer("fa", "Processing", 12_500_000)
	review(resolved, true)
	e.mustDeliver(underReview(still))
	e.mustDeliver(underReview(resolved))
	if e.send() != 0 || e.peers.calls["orders"] != 0 {
		t.Fatal("under-review SMS considered before the delay")
	}
	e.now = e.now.Add(9 * time.Minute)
	if e.send() != 0 {
		t.Fatal("sent after 9 minutes")
	}
	review(resolved, false) // the status check found the top-up meanwhile
	e.order(resolved, func(o map[string]any) { o["status"] = "Completed" })
	e.now = e.now.Add(time.Minute)
	if e.send() != 2 {
		t.Fatal("not considered after 10 minutes")
	}
	if in := e.inbox(still); len(in) != 1 || in[0].Text != "Order #123: top-up is being checked. We will text you the result." {
		t.Fatalf("still under review: %v", in)
	}
	if len(e.inbox(resolved)) != 0 || e.row(resolved.order, "order_under_review").skip != "superseded" {
		t.Fatal("resolved order was told it is under review")
	}
}

// Never text something untrue or to the wrong person.
func TestNeverUntrueOrToTheWrongPerson(t *testing.T) {
	e := setup(t)
	for _, tc := range []struct {
		name   string
		setup  func(b buyer)
		amount int64
		user   func(b buyer) uuid.UUID
		want   string
	}{
		{"order held for review", func(b buyer) {
			e.order(b, func(o map[string]any) {
				o["review"] = map[string]any{"held_reason": "paid_amount_mismatch", "supplier_review": nil}
			})
		}, 12_500_000, nil, "held_for_review"},
		{"under review without details", func(b buyer) {
			e.order(b, func(o map[string]any) { delete(o, "review"); o["under_review"] = true })
		}, 12_500_000, nil, "held_for_review"},
		{"paid amount differs from the price", nil, 12_000_000, nil, "amount_mismatch"},
		{"order already refunded", func(b buyer) { e.order(b, func(o map[string]any) { o["status"] = "Refunded" }) }, 12_500_000, nil, "superseded"},
		{"event names another user", nil, 12_500_000, func(buyer) uuid.UUID { return uuid.New() }, "user_mismatch"},
		{"identity answers for another user", func(b buyer) {
			e.contact(b, func(c map[string]any) { c["user_id"] = uuid.New() })
		}, 12_500_000, nil, "user_mismatch"},
		{"buyer turned SMS off", func(b buyer) { e.contact(b, func(c map[string]any) { c["sms_enabled"] = false }) }, 12_500_000, nil, "sms_disabled"},
		{"buyer blocked", func(b buyer) { e.contact(b, func(c map[string]any) { c["status"] = "blocked" }) }, 12_500_000, nil, "user_not_active"},
	} {
		b := e.buyer("fa", "Paid", 12_500_000)
		if tc.setup != nil {
			tc.setup(b)
		}
		p := paySucceeded(b, tc.amount)
		if tc.user != nil {
			p["user_id"] = tc.user(b)
		}
		e.mustDeliver(envelope(t, "payment-service", "PaymentSucceeded", p))
		e.send()
		if r := e.row(b.order, "payment_succeeded"); r.status != "skipped" || r.skip != tc.want {
			t.Errorf("%s: %+v", tc.name, r)
		}
		if len(e.inbox(b)) != 0 {
			t.Errorf("%s: SMS sent", tc.name)
		}
	}
	// A refund larger than the payment is never announced.
	b := e.buyer("fa", "RefundPending", 12_500_000)
	e.mustDeliver(envelope(t, "order-service", "RefundRequested", map[string]any{"refund_ref": "r", "order_id": b.order,
		"payment_id": uuid.NewString(), "user_id": b.user, "amount": money(99_000_000), "reason": "x", "actor": "system"}))
	e.send()
	if r := e.row(b.order, "refund_pending"); r.skip != "amount_mismatch" || len(e.inbox(b)) != 0 {
		t.Errorf("oversized refund: %+v", r)
	}
}

// Events from the wrong producer, of an unknown type or without an order go
// to the DLQ (permanent) and queue nothing.
func TestForeignEventsRefused(t *testing.T) {
	e := setup(t)
	b := e.buyer("fa", "Paid", 12_500_000)
	for name, env := range map[string]events.Envelope{
		"forged producer": envelope(t, "order-service", "PaymentSucceeded", paySucceeded(b, 12_500_000)),
		"unknown type":    envelope(t, "payment-service", "PaymentMaybe", paySucceeded(b, 12_500_000)),
		"no order":        envelope(t, "payment-service", "PaymentSucceeded", map[string]any{"user_id": b.user}),
		"bad payload": func() events.Envelope {
			v := envelope(t, "payment-service", "PaymentFailed", nil)
			v.Payload = []byte(`[1]`)
			return v
		}(),
	} {
		_, err := e.deliver(env)
		var p rabbitmq.PermanentError
		if !errors.As(err, &p) {
			t.Errorf("%s: %v", name, err)
		}
	}
	var n int
	_ = e.pool.QueryRow(context.Background(), `SELECT count(*) FROM notifications`).Scan(&n)
	if n != 0 {
		t.Fatalf("%d notifications queued from foreign events", n)
	}
}

// Peers or the SMS provider down: retried with backoff, never lost, never
// sent twice; given up after the last attempt.
func TestRetriesAndGivingUp(t *testing.T) {
	e := setup(t)
	b := e.buyer("en", "Paid", 12_500_000)
	e.peers.set(func() { e.peers.down["orders"] = true })
	e.mustDeliver(envelope(t, "payment-service", "PaymentSucceeded", paySucceeded(b, 12_500_000)))
	e.send()
	if r := e.row(b.order, "payment_succeeded"); r.status != "pending" || r.attempts != 1 || !strings.Contains(r.lastErr, "order-service") {
		t.Fatalf("after order-service down: %+v", r)
	}
	if e.send() != 0 {
		t.Fatal("retried before the backoff")
	}
	e.peers.set(func() { e.peers.down["orders"] = false; e.peers.down["identity"] = true })
	e.now = e.now.Add(30 * time.Second)
	e.send()
	if r := e.row(b.order, "payment_succeeded"); r.attempts != 2 || !strings.Contains(r.lastErr, "identity-service") {
		t.Fatalf("after identity down: %+v", r)
	}
	e.peers.set(func() { e.peers.down["identity"] = false })
	e.now = e.now.Add(time.Minute)
	e.send()
	if r := e.row(b.order, "payment_succeeded"); r.status != "sent" || r.attempts != 3 || len(e.inbox(b)) != 1 {
		t.Fatalf("after recovery: %+v", r)
	}

	// SMS provider down twice (mock: number ending 9991), then delivered once.
	flaky := e.buyer("fa", "Paid", 12_500_000)
	flaky.phone = "+989120009991"
	e.contact(flaky, func(c map[string]any) { c["phone"] = flaky.phone })
	e.mustDeliver(envelope(t, "payment-service", "PaymentSucceeded", paySucceeded(flaky, 12_500_000)))
	for range 3 {
		e.send()
		e.now = e.now.Add(5 * time.Minute)
	}
	if r := e.row(flaky.order, "payment_succeeded"); r.status != "sent" || r.attempts != 3 || len(e.inbox(flaky)) != 1 {
		t.Fatalf("flaky provider: %+v, %d messages", r, len(e.inbox(flaky)))
	}

	// An invalid number fails at once (no pointless retries).
	bad := e.buyer("fa", "Paid", 12_500_000)
	e.contact(bad, func(c map[string]any) { c["phone"] = "+989120009990" })
	e.mustDeliver(envelope(t, "payment-service", "PaymentSucceeded", paySucceeded(bad, 12_500_000)))
	e.send()
	if r := e.row(bad.order, "payment_succeeded"); r.status != "failed" || r.attempts != 1 {
		t.Fatalf("invalid number: %+v", r)
	}

	// An unknown order is not transient either.
	ghost := buyer{order: uuid.New(), user: uuid.New()}
	e.mustDeliver(envelope(t, "payment-service", "PaymentFailed", map[string]any{"order_id": ghost.order, "user_id": ghost.user}))
	e.send()
	if r := e.row(ghost.order, "payment_failed"); r.status != "failed" {
		t.Fatalf("unknown order: %+v", r)
	}

	// order-service down for good: gives up after 8 attempts.
	gone := e.buyer("fa", "Paid", 12_500_000)
	e.mustDeliver(envelope(t, "payment-service", "PaymentSucceeded", paySucceeded(gone, 12_500_000)))
	e.peers.set(func() { e.peers.down["orders"] = true })
	for range 10 {
		e.send()
		e.now = e.now.Add(31 * time.Minute)
	}
	if r := e.row(gone.order, "payment_succeeded"); r.status != "failed" || r.attempts != 8 {
		t.Fatalf("gave up: %+v", r)
	}
	e.peers.set(func() { e.peers.down["orders"] = false })

	// A message due more than 24 hours ago is no longer sent.
	late := e.buyer("fa", "Paid", 12_500_000)
	e.mustDeliver(envelope(t, "payment-service", "PaymentSucceeded", paySucceeded(late, 12_500_000)))
	e.now = e.now.Add(25 * time.Hour)
	e.send()
	if r := e.row(late.order, "payment_succeeded"); r.skip != "too_late" || len(e.inbox(late)) != 0 {
		t.Fatalf("late: %+v", r)
	}
}

// A sent, skipped or failed notification is history: the database refuses
// to change or delete it.
func TestFinalRowsAreImmutable(t *testing.T) {
	e := setup(t)
	b := e.buyer("fa", "Paid", 12_500_000)
	e.mustDeliver(envelope(t, "payment-service", "PaymentSucceeded", paySucceeded(b, 12_500_000)))
	e.send()
	ctx := context.Background()
	if _, err := e.pool.Exec(ctx, `UPDATE notifications SET status = 'pending' WHERE order_id = $1`, b.order); err == nil {
		t.Error("sent notification changed")
	}
	if _, err := e.pool.Exec(ctx, `DELETE FROM notifications WHERE order_id = $1`, b.order); err == nil {
		t.Error("notification deleted")
	}
}

// Two senders at once never send the same message twice.
func TestConcurrentSenders(t *testing.T) {
	e := setup(t)
	var bs []buyer
	for range 20 {
		b := e.buyer("fa", "Paid", 12_500_000)
		bs = append(bs, b)
		e.mustDeliver(envelope(t, "payment-service", "PaymentSucceeded", paySucceeded(b, 12_500_000)))
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() { defer wg.Done(); _, _ = e.svc.SendDue(context.Background(), 100) }()
	}
	wg.Wait()
	for _, b := range bs {
		if n := len(e.inbox(b)); n != 1 {
			t.Errorf("%d messages to one buyer", n)
		}
	}
}

func (e *env) token(scopes ...string) string {
	now := time.Now()
	c := auth.Claims{RegisteredClaims: jwt.RegisteredClaims{Issuer: "iss", Subject: "svc:admin-panel", Audience: jwt.ClaimStrings{"aud"},
		IssuedAt: jwt.NewNumericDate(now), ExpiresAt: jwt.NewNumericDate(now.Add(time.Minute))}, Type: auth.TypeService, Scope: scopes}
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, c)
	tok.Header["kid"] = "k1"
	s, _ := tok.SignedString(e.key)
	return s
}

func (e *env) get(path, bearer string) (int, map[string]any) {
	e.t.Helper()
	req, _ := http.NewRequest(http.MethodGet, e.srv.URL+path, nil)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	e.contract.Check(e.t, req, res, raw)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return res.StatusCode, out
}

func TestAdminAPI(t *testing.T) {
	e := setup(t)
	b := e.buyer("ps", "Paid", 12_500_000)
	e.mustDeliver(envelope(t, "payment-service", "PaymentSucceeded", paySucceeded(b, 12_500_000)))
	e.send()
	read := e.token("notifications:read")
	code, body := e.get("/internal/v1/notifications?order_id="+b.order.String(), read)
	items, _ := body["items"].([]any)
	if code != 200 || len(items) != 1 || items[0].(map[string]any)["language"] != "en" || items[0].(map[string]any)["status"] != "sent" {
		t.Fatalf("list: %d %v", code, body)
	}
	if code, _ := e.get("/internal/v1/notifications?user_id="+b.user.String()+"&limit=1", read); code != 200 {
		t.Fatalf("by user: %d", code)
	}
	for name, c := range map[string]struct {
		path, tok string
		want      int
	}{
		"no filter":       {"/internal/v1/notifications", read, 400},
		"bad id":          {"/internal/v1/notifications?order_id=x", read, 400},
		"bad limit":       {"/internal/v1/notifications?order_id=" + b.order.String() + "&limit=500", read, 400},
		"no token":        {"/internal/v1/notifications?order_id=" + b.order.String(), "", 401},
		"wrong scope":     {"/internal/v1/notifications?order_id=" + b.order.String(), e.token("orders:read"), 403},
		"inbox, no admin": {"/internal/v1/dev/sms?phone=" + b.phone, read, 403},
	} {
		if code, _ := e.get(c.path, c.tok); code != c.want {
			t.Errorf("%s: %d want %d", name, code, c.want)
		}
	}
	code, body = e.get("/internal/v1/dev/sms?phone="+strings.ReplaceAll(b.phone, "+", "%2B"), e.token("admin"))
	if items, _ := body["items"].([]any); code != 200 || len(items) != 1 {
		t.Fatalf("inbox: %d %v", code, body)
	}
}

// The queue is bound to exactly the six trigger events: published through
// the real broker, each reaches the service once; others do not.
func TestQueueBindings(t *testing.T) {
	e := setup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	conn := rabbitmq.NewConn(testinfra.RabbitMQ(t))
	defer conn.Close()
	cons := &rabbitmq.Consumer{Conn: conn, DB: e.pool, Queue: eventsadapter.Queue, Handler: eventsadapter.Handler(e.svc),
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	go func() { _ = cons.Run(ctx) }()
	pub := &rabbitmq.Publisher{Conn: conn}
	publish := func(service string, env events.Envelope) {
		body, _ := json.Marshal(env)
		for {
			err := pub.Publish(ctx, outbox.Message{ID: env.EventID.String(), RoutingKey: events.RoutingKey(service, env.EventType), EventType: env.EventType, Body: body})
			if err == nil || ctx.Err() != nil {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	b := e.buyer("fa", "Paid", 12_500_000)
	// Wait for the queue: publish a probe until it is queued.
	ok := map[string]string{"PaymentSucceeded": "payment", "PaymentFailed": "payment", "RefundCompleted": "payment",
		"OrderCompleted": "order", "RefundRequested": "order", "SupplierOrderUnderReview": "provider"}
	producers := map[string]string{"payment": "payment-service", "order": "order-service", "provider": "provider-engine"}
	deadline := time.Now().Add(30 * time.Second)
	for typ, svc := range ok {
		var env events.Envelope
		for {
			env = envelope(t, producers[svc], typ, map[string]any{"order_id": b.order, "user_id": b.user, "amount": money(12_500_000)})
			publish(svc, env)
			time.Sleep(200 * time.Millisecond)
			var n int
			_ = e.pool.QueryRow(ctx, `SELECT count(*) FROM notifications WHERE event_type = $1`, typ).Scan(&n)
			if n == 1 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s never reached the service", typ)
			}
		}
	}
	// Not bound: OrderProcessing and UserRegistered produce no SMS.
	publish("order", envelope(t, "order-service", "OrderProcessing", map[string]any{"order_id": uuid.New()}))
	publish("identity", envelope(t, "identity-service", "UserRegistered", map[string]any{"user_id": uuid.New()}))
	time.Sleep(time.Second)
	var n int
	_ = e.pool.QueryRow(ctx, `SELECT count(*) FROM notifications`).Scan(&n)
	if n != len(ok) {
		t.Fatalf("%d notifications, want %d", n, len(ok))
	}
}
