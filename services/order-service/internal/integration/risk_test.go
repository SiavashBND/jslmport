//go:build integration

package integration

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/siavashbnd/jslmport/services/order-service/internal/app"
	"github.com/siavashbnd/jslmport/shared/go/auth"
)

// Attack and abuse tests for the fraud controls (ADR-0011).

func strict(e *env) {
	e.svc.Risk = app.RiskLimits{UserDailyOrders: 3, UserDailyAmount: 1 << 40, RecipientDailyOrders: 4,
		RecipientDailyUsers: 2, BurstOrders: 1000, BurstWindow: time.Minute}
}

func (e *env) newUser() (uuid.UUID, string) {
	u := uuid.New()
	return u, e.token(u.String(), auth.TypeAccess)
}

func (e *env) place(user uuid.UUID, tok, msisdn, k string) resp {
	e.t.Helper()
	return e.order(tok, e.pricing.add(user, 10*time.Minute).String(), msisdn, k)
}

func (e *env) riskRules() []string {
	e.t.Helper()
	rows, err := e.pool.Query(context.Background(), `SELECT rule FROM risk_events ORDER BY id`)
	if err != nil {
		e.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var r string
		_ = rows.Scan(&r)
		out = append(out, r)
	}
	return out
}

func TestRiskDailyCapsPerUserAndRecipient(t *testing.T) {
	e := setup(t)
	strict(e)
	user, tok := e.newUser()
	for i := range 3 {
		if r := e.place(user, tok, fmt.Sprintf("+9379000000%d", i), fmt.Sprintf("u%d", i)); r.code != 201 {
			t.Fatalf("order %d: %d %v", i, r.code, r.body)
		}
	}
	// 4th order of the day for this user: refused, quote untouched.
	calls := e.pricing.consumeCalls.Load()
	r := e.place(user, tok, "+93790000009", "u3")
	if r.code != 422 || r.errCode() != "DAILY_LIMIT_REACHED" || r.body["error"].(map[string]any)["details"].(map[string]any)["limit"] != "user_orders" {
		t.Fatalf("user cap: %d %v", r.code, r.body)
	}
	if e.pricing.consumeCalls.Load() != calls {
		t.Fatal("a refused order must not consume the quote")
	}
	// Cancelling does not give the slot back.
	e.exec(`UPDATE orders SET status = 'Cancelled' WHERE user_id = $1`, user)
	if r := e.place(user, tok, "+93790000009", "u4"); r.code != 422 {
		t.Fatalf("cancel and re-order: %d", r.code)
	}
	// After 24 hours the window has moved on.
	e.clock.Store(int64(24*time.Hour + time.Minute))
	if r := e.place(user, tok, "+93790000009", "u5"); r.code != 201 {
		t.Fatalf("next day: %d %v", r.code, r.body)
	}

	// Recipient cap: one number gets at most 4 orders a day, from anyone.
	e2 := setup(t)
	strict(e2)
	e2.svc.Risk.RecipientDailyUsers = 1000
	for i := range 4 {
		u, tk := e2.newUser()
		if r := e2.place(u, tk, roshanNumber, "r"); r.code != 201 {
			t.Fatalf("recipient order %d: %d %v", i, r.code, r.body)
		}
	}
	u, tk := e2.newUser()
	if r := e2.place(u, tk, roshanNumber, "r"); r.code != 422 || r.body["error"].(map[string]any)["details"].(map[string]any)["limit"] != "recipient_orders" {
		t.Fatalf("recipient cap: %d %v", r.code, r.body)
	}
}

func TestRiskDailyAmountCap(t *testing.T) {
	e := setup(t)
	e.svc.Risk = app.RiskLimits{UserDailyOrders: 100, UserDailyAmount: 3_000_000, RecipientDailyOrders: 100,
		RecipientDailyUsers: 100, BurstOrders: 100, BurstWindow: time.Minute}
	user, tok := e.newUser()
	if r := e.place(user, tok, roshanNumber, "a1"); r.code != 201 { // 1,521,000
		t.Fatal(r.code)
	}
	r := e.place(user, tok, roshanNumber, "a2") // would make 3,042,000
	if r.code != 422 || r.body["error"].(map[string]any)["details"].(map[string]any)["limit"] != "user_amount" {
		t.Fatalf("amount cap: %d %v", r.code, r.body)
	}
}

func TestRiskBurstAndManyAccountsForOneNumber(t *testing.T) {
	e := setup(t)
	e.svc.Risk = app.RiskLimits{UserDailyOrders: 100, UserDailyAmount: 1 << 40, RecipientDailyOrders: 100,
		RecipientDailyUsers: 2, BurstOrders: 2, BurstWindow: 5 * time.Minute}
	user, tok := e.newUser()
	for i := range 2 {
		if r := e.place(user, tok, fmt.Sprintf("+9379100000%d", i), fmt.Sprintf("b%d", i)); r.code != 201 {
			t.Fatal(r.code)
		}
	}
	r := e.place(user, tok, "+93791000009", "b2")
	if r.code != 429 || r.errCode() != "ORDER_RATE_LIMITED" {
		t.Fatalf("burst: %d %v", r.code, r.body)
	}
	e.clock.Store(int64(6 * time.Minute))
	if r := e.place(user, tok, "+93791000009", "b3"); r.code != 201 {
		t.Fatalf("after the burst window: %d", r.code)
	}

	// Three different accounts for one number within a day: the third is
	// refused with a vague message and the attempt is logged for review.
	target := "+93799999999"
	for i := range 2 {
		u, tk := e.newUser()
		if r := e.place(u, tk, target, "m"); r.code != 201 {
			t.Fatalf("account %d: %d", i, r.code)
		}
	}
	u, tk := e.newUser()
	r = e.place(u, tk, target, "m")
	if r.code != 403 || r.errCode() != "ORDER_REFUSED" || strings.Contains(fmt.Sprint(r.body), "account") {
		t.Fatalf("many accounts: %d %v", r.code, r.body)
	}
	rules := e.riskRules()
	if len(rules) != 2 || rules[0] != "user_burst" || rules[1] != "recipient_many_accounts" {
		t.Fatalf("risk events: %v", rules)
	}
}

// Ten simultaneous orders from one user with a cap of three: exactly three
// are stored. The check inside the transaction holds under concurrency.
func TestRiskCapsHoldUnderConcurrency(t *testing.T) {
	e := setup(t)
	strict(e)
	user, tok := e.newUser()
	quotes := make([]string, 10)
	for i := range quotes {
		quotes[i] = e.pricing.add(user, 10*time.Minute).String()
	}
	var wg sync.WaitGroup
	codes := make([]int, 10)
	for i := range codes {
		wg.Go(func() {
			codes[i] = e.order(tok, quotes[i], fmt.Sprintf("+9379200000%d", i), fmt.Sprintf("c%d", i)).code
		})
	}
	wg.Wait()
	created := 0
	for _, c := range codes {
		switch c {
		case 201:
			created++
		case 422:
		default:
			t.Fatalf("codes: %v", codes)
		}
	}
	var n int
	_ = e.pool.QueryRow(context.Background(), `SELECT count(*) FROM orders WHERE user_id = $1`, user).Scan(&n)
	if created != 3 || n != 3 {
		t.Fatalf("created %d, stored %d, want 3 (codes %v)", created, n, codes)
	}
}

func TestBlocklist(t *testing.T) {
	e := setup(t)
	admin := e.token("svc:admin-service", auth.TypeService, "admin")
	reader := e.token("svc:reader", auth.TypeService, "orders:read")
	user, tok := e.newUser()

	block := func(kind, value string, exp *time.Time) resp {
		body := map[string]any{"kind": kind, "value": value, "reason": "fraud report #12", "admin_id": "ops-1"}
		if exp != nil {
			body["expires_at"] = exp
		}
		return e.call("POST", "/internal/v1/risk/blocks", admin, body)
	}
	if r := e.call("POST", "/internal/v1/risk/blocks", reader, map[string]any{"kind": "msisdn", "value": roshanNumber, "reason": "xxx", "admin_id": "a"}); r.code != 403 {
		t.Fatalf("reader blocks: %d", r.code)
	}
	if r := block("msisdn", "+98912", nil); r.code != 400 {
		t.Fatalf("invalid number: %d", r.code)
	}
	if r := block("msisdn", roshanNumber, nil); r.code != 201 || r.body["action"] != "block" {
		t.Fatalf("block number: %d %v", r.code, r.body)
	}
	r := e.place(user, tok, roshanNumber, "x1")
	if r.code != 403 || r.errCode() != "ORDER_REFUSED" {
		t.Fatalf("order to a blocked number: %d %v", r.code, r.body)
	}
	if r := e.place(user, tok, "+93790000001", "x2"); r.code != 201 {
		t.Fatalf("other number: %d", r.code)
	}

	exp := time.Now().Add(time.Hour)
	if r := block("user", user.String(), &exp); r.code != 201 {
		t.Fatalf("block user: %d %v", r.code, r.body)
	}
	if r := e.place(user, tok, "+93790000002", "x3"); r.code != 403 {
		t.Fatalf("blocked user: %d", r.code)
	}
	e.clock.Store(int64(2 * time.Hour)) // the user block expired
	if r := e.place(user, tok, "+93790000002", "x4"); r.code != 201 {
		t.Fatalf("after expiry: %d %v", r.code, r.body)
	}

	un := e.call("POST", "/internal/v1/risk/blocks/unblock", admin, map[string]any{"kind": "msisdn", "value": roshanNumber, "reason": "cleared", "admin_id": "ops-2"})
	if un.code != 200 || un.body["action"] != "unblock" {
		t.Fatalf("unblock: %d %v", un.code, un.body)
	}
	if r := e.place(user, tok, roshanNumber, "x5"); r.code != 201 {
		t.Fatalf("after unblock: %d", r.code)
	}
	// History is kept (append-only), not edited.
	list := e.call("GET", "/internal/v1/risk/blocks?kind=msisdn&value=%2B93791234567", reader, nil)
	if items := list.body["items"].([]any); len(items) != 2 {
		t.Fatalf("block history: %v", list.body)
	}
	if _, err := e.pool.Exec(context.Background(), `DELETE FROM blocklist`); err == nil {
		t.Fatal("blocklist rows can be deleted")
	}
	ev := e.call("GET", "/internal/v1/risk/events", reader, nil)
	if n := len(ev.body["items"].([]any)); n != 2 {
		t.Fatalf("risk events: %v", ev.body)
	}
}

// The audit log refuses edits, and an edit made by bypassing the database
// protections is caught by the hash chain.
func TestAuditLogTamperEvident(t *testing.T) {
	e := setup(t)
	admin := e.token("svc:admin-service", auth.TypeService, "admin")
	for i := range 3 {
		r := e.call("POST", "/internal/v1/risk/blocks", admin, map[string]any{
			"kind": "msisdn", "value": fmt.Sprintf("+9379300000%d", i), "reason": "test block", "admin_id": "ops-1"},
			func(r *http.Request) { r.Header.Set("X-Admin-IP", "10.1.2.3") })
		if r.code != 201 {
			t.Fatal(r.code)
		}
	}
	au := e.call("GET", "/internal/v1/audit", admin, nil)
	items := au.body["items"].([]any)
	first := items[len(items)-1].(map[string]any)
	if len(items) != 3 || first["client_ip"] != "10.1.2.3" || first["via"] != "svc:admin-service" || first["actor_id"] != "ops-1" {
		t.Fatalf("audit entries: %v", au.body)
	}
	ctx := context.Background()
	for _, sql := range []string{`UPDATE admin_audit SET actor_id = 'someone-else' WHERE id = 2`, `DELETE FROM admin_audit WHERE id = 2`, `TRUNCATE admin_audit`} {
		if _, err := e.pool.Exec(ctx, sql); err == nil {
			t.Fatalf("allowed: %s", sql)
		}
	}
	if v := e.call("GET", "/internal/v1/audit/verify", admin, nil); v.body["ok"] != true {
		t.Fatalf("verify: %v", v.body)
	}
	// Someone with superuser rights disables the guard and rewrites entry 2.
	e.exec(`ALTER TABLE admin_audit DISABLE TRIGGER admin_audit_append_only`)
	e.exec(`UPDATE admin_audit SET actor_id = 'someone-else' WHERE id = 2`)
	v := e.call("GET", "/internal/v1/audit/verify", admin, nil)
	if v.body["ok"] != false || v.body["broken_at"] != 2.0 || v.body["problem"] != "content changed" {
		t.Fatalf("tampered chain: %v", v.body)
	}
	e.exec(`DELETE FROM admin_audit WHERE id = 2`)
	if v := e.call("GET", "/internal/v1/audit/verify", admin, nil); v.body["ok"] != false || v.body["problem"] != "entry 2 missing" {
		t.Fatalf("deleted entry: %v", v.body)
	}
}

func TestRefundNeedsTwoAdmins(t *testing.T) {
	e := setup(t)
	admin := e.token("svc:admin-service", auth.TypeService, "admin")
	user, tok := e.newUser()
	id := e.place(user, tok, roshanNumber, "k").body["id"].(string)
	e.exec(`UPDATE orders SET status = 'SupplierFailed', payment_id = $2 WHERE id = $1`, id, uuid.New())

	act := func(path, who string, k string) resp {
		return e.call("POST", "/internal/v1/orders/"+id+path, admin, map[string]any{"admin_id": who, "reason": "provider failed"}, key(k))
	}
	if r := act("/refund/approve", "ops-2", "n0"); r.code != 422 || r.errCode() != "NO_PENDING_REFUND_REQUEST" {
		t.Fatalf("approve without request: %d %v", r.code, r.body)
	}
	if r := act("/refund", "ops-1", "n1"); r.code != 202 {
		t.Fatalf("request: %d", r.code)
	}
	if r := act("/refund", "ops-3", "n2"); r.code != 409 || r.errCode() != "REFUND_REQUEST_ALREADY_PENDING" {
		t.Fatalf("second request: %d %v", r.code, r.body)
	}
	// Same person with different letter case or spaces is still the same person.
	if r := act("/refund/approve", " OPS-1 ", "n3"); r.code != 403 {
		t.Fatalf("self approval: %d", r.code)
	}
	if r := act("/refund/reject", "ops-2", "n4"); r.code != 200 || r.body["refund_request"].(map[string]any)["status"] != "rejected" {
		t.Fatalf("reject: %d %v", r.code, r.body)
	}
	if r := act("/refund/approve", "ops-2", "n5"); r.code != 422 {
		t.Fatalf("approve after reject: %d", r.code)
	}
	if o := e.call("GET", "/internal/v1/orders/"+id, admin, nil); o.body["status"] != "SupplierFailed" {
		t.Fatalf("rejected refund moved the order: %v", o.body["status"])
	}
	// A database-level guard too: requester = approver is impossible.
	if _, err := e.pool.Exec(context.Background(), `INSERT INTO refund_approvals (id, order_id, requested_by, reason, status, decided_by, created_at, decided_at)
		VALUES ($1, $2, 'x', 'r', 'approved', 'x', now(), now())`, uuid.New(), id); err == nil {
		t.Fatal("database accepted a self-approved refund")
	}
	// Two concurrent approvals of one request by two admins: one wins.
	if r := act("/refund", "ops-1", "n6"); r.code != 202 {
		t.Fatal(r.code)
	}
	var wg sync.WaitGroup
	codes := make([]int, 2)
	for i, who := range []string{"ops-2", "ops-3"} {
		wg.Go(func() { codes[i] = act("/refund/approve", who, "n7-"+who).code })
	}
	wg.Wait()
	if ok := map[bool]int{true: 1}[codes[0] == 200] + map[bool]int{true: 1}[codes[1] == 200]; ok != 1 {
		t.Fatalf("concurrent approvals: %v", codes)
	}
	var events int
	_ = e.pool.QueryRow(context.Background(), `SELECT count(*) FROM outbox WHERE aggregate_id = $1 AND event_type = 'RefundRequested'`, id).Scan(&events)
	if events != 1 {
		t.Fatalf("RefundRequested events: %d", events)
	}
}

// The unpaid timeout asks payment-service first: an order whose payment
// went through or is held for review is never cancelled.
func TestUnpaidTimeoutRespectsPayment(t *testing.T) {
	e := setup(t)
	user, tok := e.newUser()
	ids := map[string]string{}
	for _, st := range []string{"failed", "redirected", "succeeded", "needs_review"} {
		id := e.place(user, tok, roshanNumber, "t-"+st).body["id"].(string)
		r := e.call("POST", "/api/v1/orders/"+id+"/pay", tok, nil, key("p-"+st))
		if r.code != 200 {
			t.Fatalf("pay %s: %d %v", st, r.code, r.body)
		}
		e.payments.mu.Lock()
		e.payments.intents[id]["status"] = st
		e.payments.mu.Unlock()
		ids[st] = id
	}
	e.clock.Store(int64(31 * time.Minute))
	n, err := e.svc.ExpireUnpaid(context.Background())
	if err != nil || n != 1 {
		t.Fatalf("sweep: %d %v", n, err)
	}
	want := map[string]string{"failed": "Cancelled", "redirected": "AwaitingPayment", "succeeded": "AwaitingPayment", "needs_review": "AwaitingPayment"}
	for st, id := range ids {
		if o := e.call("GET", "/api/v1/orders/"+id, tok, nil); o.body["status"] != want[st] {
			t.Errorf("payment %s: order %v", st, o.body["status"])
		}
	}
	rules := strings.Join(e.riskRules(), ",")
	if rules != "unpaid_timeout_payment_succeeded,held_payment_needs_review" &&
		rules != "held_payment_needs_review,unpaid_timeout_payment_succeeded" {
		t.Fatalf("risk events: %s", rules)
	}
	// The payment held for review holds its order (it shows in the panel and
	// is not swept again); a second sweep records nothing new.
	if o := e.call("GET", "/api/v1/orders/"+ids["needs_review"], tok, nil); o.body["status"] != "AwaitingPayment" {
		t.Fatal(o.body)
	}
	if n := e.count(`SELECT count(*) FROM orders WHERE id = $1 AND held_reason = 'payment_needs_review'`, ids["needs_review"]); n != 1 {
		t.Fatal("order of a held payment not held")
	}
	_, _ = e.svc.ExpireUnpaid(context.Background())
	if n := e.count(`SELECT count(*) FROM risk_events WHERE rule = 'held_payment_needs_review'`); n != 1 {
		t.Fatalf("held order swept again: %d", n)
	}
	// payment-service unreachable: nothing is cancelled blindly.
	id := e.place(user, tok, "+93790000077", "t-down").body["id"].(string)
	_ = e.call("POST", "/api/v1/orders/"+id+"/pay", tok, nil, key("p-down"))
	e.payments.down.Store(true)
	e.clock.Store(int64(70 * time.Minute))
	_, _ = e.svc.ExpireUnpaid(context.Background())
	if o := e.call("GET", "/api/v1/orders/"+id, tok, nil); o.body["status"] != "AwaitingPayment" {
		t.Fatalf("cancelled without knowing the payment: %v", o.body["status"])
	}
}
