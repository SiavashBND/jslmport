//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	eventsadapter "github.com/siavashbnd/jslmport/services/order-service/internal/adapters/events"
	"github.com/siavashbnd/jslmport/services/order-service/internal/app"
	"github.com/siavashbnd/jslmport/services/order-service/internal/domain"
	"github.com/siavashbnd/jslmport/shared/go/auth"
	"github.com/siavashbnd/jslmport/shared/go/events"
	"github.com/siavashbnd/jslmport/shared/go/pgxutil"
	"github.com/siavashbnd/jslmport/shared/go/rabbitmq"
)

const payAmount = 1521000 // IRR, the stub quote's locked price

var faceValue = map[string]any{"amount": 10000, "currency": "AFN"}

// paidOrder creates an order and opens its payment: AwaitingPayment.
func (e *env) awaiting(user uuid.UUID, k string) (orderID, paymentID string) {
	e.t.Helper()
	tok := e.token(user.String(), auth.TypeAccess)
	r := e.order(tok, e.pricing.add(user, 10*time.Minute).String(), roshanNumber, k, correlation("corr-"+k))
	if r.code != 201 {
		e.t.Fatalf("create: %d %v", r.code, r.body)
	}
	orderID = r.body["id"].(string)
	p := e.call("POST", "/api/v1/orders/"+orderID+"/pay", tok, nil, key("pay-"+k))
	if p.code != 201 && p.code != 200 {
		e.t.Fatalf("pay: %d %v", p.code, p.body)
	}
	return orderID, p.body["payment_id"].(string)
}

func (e *env) event(producer, typ string, payload map[string]any) events.Envelope {
	e.t.Helper()
	env, err := events.New(context.Background(), producer, typ, 1, payload["order_id"].(string), payload)
	if err != nil {
		e.t.Fatal(err)
	}
	return env
}

func paySucceeded(order, payment string, user uuid.UUID, amount int64) map[string]any {
	return map[string]any{"order_id": order, "payment_id": payment, "user_id": user.String(),
		"amount": map[string]any{"amount": amount, "currency": "IRR"}, "gateway_reference": "GW-1"}
}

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

func permanent(err error) bool {
	var p rabbitmq.PermanentError
	return errors.As(err, &p)
}

func (e *env) admin() string { return e.token("svc:admin-service", auth.TypeService, "admin") }

func (e *env) get(id string) map[string]any {
	e.t.Helper()
	r := e.call("GET", "/internal/v1/orders/"+id, e.admin(), nil)
	if r.code != 200 {
		e.t.Fatalf("get: %d %v", r.code, r.body)
	}
	return r.body
}

func review(o map[string]any) map[string]any { return o["review"].(map[string]any) }

func (e *env) dispatch() int {
	e.t.Helper()
	n, err := e.svc.DispatchDue(context.Background(), 50)
	if err != nil {
		e.t.Fatal(err)
	}
	return n
}

func (e *env) types(id string) string {
	var out []string
	for _, x := range e.outbox(id) {
		out = append(out, x.Type)
	}
	return strings.Join(out, ",")
}

func (e *env) count(sql string, args ...any) int {
	e.t.Helper()
	var n int
	if err := e.pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

func (e *env) supplierEvent(typ, order string, extra map[string]any) events.Envelope {
	so := e.provider.supplier(order)
	p := map[string]any{"order_id": order, "supplier_order_id": so["id"], "provider_code": "mock-a",
		"face_value": faceValue}
	for k, v := range extra {
		p[k] = v
	}
	return e.event("provider-engine", typ, p)
}

// ---- happy path ---------------------------------------------------------------------

func TestSagaHappyPath(t *testing.T) {
	e := setup(t)
	user := uuid.New()
	id, payment := e.awaiting(user, "h1")

	ev := e.event("payment-service", "PaymentSucceeded", paySucceeded(id, payment, user, payAmount))
	e.mustDeliver(ev)
	if dup, err := e.deliver(ev); err != nil || !dup {
		t.Fatalf("redelivery must be a no-op: dup=%v err=%v", dup, err)
	}
	if o := e.get(id); o["status"] != "Paid" || o["under_review"] != false {
		t.Fatalf("after payment: %v", o)
	}

	// The dispatcher hands it over exactly once.
	if n := e.dispatch(); n != 1 {
		t.Fatalf("dispatched %d", n)
	}
	if n := e.dispatch(); n != 0 || e.provider.submits.Load() != 1 {
		t.Fatalf("second dispatch: %d, submits %d", n, e.provider.submits.Load())
	}
	so := e.provider.supplier(id)
	o := e.get(id)
	if o["status"] != "Processing" || o["provider_request_id"] != so["id"] {
		t.Fatalf("after dispatch: %v", o)
	}
	if k := e.provider.keys[0]; k != "supplier-"+id {
		t.Fatalf("idempotency key %q", k)
	}

	e.mustDeliver(e.supplierEvent("SupplierOrderCreated", id, nil))
	e.mustDeliver(e.supplierEvent("SupplierOrderSucceeded", id, map[string]any{"provider_reference": "TX-9"}))
	if o := e.get(id); o["status"] != "Completed" {
		t.Fatalf("after success: %v", o)
	}
	if got := e.types(id); got != "OrderCreated,OrderProcessing,OrderCompleted" {
		t.Fatalf("outbox: %s", got)
	}
	ob := e.outbox(id)
	for _, x := range ob {
		if x.Env["correlation_id"] != "corr-h1" {
			t.Fatalf("correlation lost: %v", x.Env["correlation_id"])
		}
	}
	if p := ob[2].Env["payload"].(map[string]any); p["provider_reference"] != "TX-9" || p["pay_amount"].(map[string]any)["amount"] != float64(payAmount) {
		t.Fatalf("OrderCompleted payload: %v", p)
	}
	tl := e.call("GET", "/internal/v1/orders/"+id+"/timeline", e.admin(), nil)
	var path []string
	for _, x := range tl.body["entries"].([]any) {
		path = append(path, x.(map[string]any)["to_status"].(string))
	}
	if strings.Join(path, ">") != "Created>AwaitingPayment>Paid>Processing>Completed" {
		t.Fatalf("timeline: %v", path)
	}
	// A late failure report for a completed order changes nothing.
	e.mustDeliver(e.supplierEvent("SupplierOrderFailed", id, map[string]any{"error": map[string]any{"code": "TIMEOUT"}}))
	if o := e.get(id); o["status"] != "Completed" {
		t.Fatalf("completed order moved: %v", o["status"])
	}
}

// ---- attacks on the payment step -------------------------------------------------------

func TestSagaPaymentChecks(t *testing.T) {
	e := setup(t)
	user := uuid.New()
	userTok := e.token(user.String(), auth.TypeAccess)

	// Forged producer: dead-lettered, order unchanged.
	id, payment := e.awaiting(user, "a1")
	_, err := e.deliver(e.event("provider-engine", "PaymentSucceeded", paySucceeded(id, payment, user, payAmount)))
	if !permanent(err) {
		t.Fatalf("forged producer: %v", err)
	}
	// Unknown order: dead-lettered.
	_, err = e.deliver(e.event("payment-service", "PaymentSucceeded", paySucceeded(uuid.NewString(), payment, user, payAmount)))
	if !permanent(err) {
		t.Fatalf("unknown order: %v", err)
	}
	// Missing amount: dead-lettered.
	_, err = e.deliver(e.event("payment-service", "PaymentSucceeded", map[string]any{"order_id": id, "payment_id": payment}))
	if !permanent(err) {
		t.Fatalf("incomplete event: %v", err)
	}
	if o := e.get(id); o["status"] != "AwaitingPayment" {
		t.Fatalf("rejected events moved the order: %v", o["status"])
	}

	// Paid amount differs from the locked price: held, never dispatched.
	e.mustDeliver(e.event("payment-service", "PaymentSucceeded", paySucceeded(id, payment, user, payAmount-1000)))
	o := e.get(id)
	if o["status"] != "AwaitingPayment" || review(o)["held_reason"] != "paid_amount_mismatch" || o["under_review"] != true {
		t.Fatalf("amount mismatch: %v", o)
	}
	if mine := e.call("GET", "/api/v1/orders/"+id, userTok, nil); mine.body["under_review"] != true || mine.body["review"] != nil {
		t.Fatalf("user view must say under review without internal details: %v", mine.body)
	}
	if e.dispatch() != 0 || e.provider.submits.Load() != 0 {
		t.Fatal("held order dispatched")
	}
	// Held: neither the user nor an admin can move it, nor can the sweeper.
	if r := e.call("POST", "/api/v1/orders/"+id+"/cancel", userTok, nil); r.code != 409 || r.errCode() != app.CodeOrderHeld {
		t.Fatalf("cancel held: %d %v", r.code, r.body)
	}
	e.clock.Add(int64(time.Hour))
	if _, err := e.svc.ExpireUnpaid(context.Background()); err != nil {
		t.Fatal(err)
	}
	if o := e.get(id); o["status"] != "AwaitingPayment" {
		t.Fatalf("held order expired: %v", o["status"])
	}
	e.clock.Store(0)
	// A correct payment event arriving later is recorded, not applied.
	e.mustDeliver(e.event("payment-service", "PaymentSucceeded", paySucceeded(id, payment, user, payAmount)))
	if o := e.get(id); o["status"] != "AwaitingPayment" {
		t.Fatalf("held order moved by a later event: %v", o["status"])
	}
	if n := e.count(`SELECT count(*) FROM risk_events WHERE order_id = $1 AND rule = 'event_while_held'`, id); n != 1 {
		t.Fatalf("event while held not recorded: %d", n)
	}

	// Payment of another payment id or another user: held.
	id2, _ := e.awaiting(user, "a2")
	e.mustDeliver(e.event("payment-service", "PaymentSucceeded", paySucceeded(id2, uuid.NewString(), user, payAmount)))
	if o := e.get(id2); review(o)["held_reason"] != "payment_mismatch" {
		t.Fatalf("other payment: %v", o)
	}
	id3, pay3 := e.awaiting(user, "a3")
	e.mustDeliver(e.event("payment-service", "PaymentSucceeded", paySucceeded(id3, pay3, uuid.New(), payAmount)))
	if o := e.get(id3); review(o)["held_reason"] != "payment_mismatch" {
		t.Fatalf("other user: %v", o)
	}

	// Payment failed, then (late) succeeded: money for a closed order is held.
	id4, pay4 := e.awaiting(user, "a4")
	e.mustDeliver(e.event("payment-service", "PaymentFailed", map[string]any{"order_id": id4, "payment_id": pay4, "reason": "cancelled_by_user"}))
	if o := e.get(id4); o["status"] != "PaymentFailed" {
		t.Fatalf("payment failed: %v", o["status"])
	}
	e.mustDeliver(e.event("payment-service", "PaymentSucceeded", paySucceeded(id4, pay4, user, payAmount)))
	if o := e.get(id4); o["status"] != "PaymentFailed" || review(o)["held_reason"] != "paid_after_close" {
		t.Fatalf("paid after close: %v", o)
	}

	// Held orders are listed for the admin panel.
	h := e.call("GET", "/internal/v1/orders?held=true", e.admin(), nil)
	if n := len(h.body["items"].([]any)); n != 4 {
		t.Fatalf("held list: %d", n)
	}
	if e.dispatch() != 0 {
		t.Fatal("a held order was dispatched")
	}
}

// ---- refund policy after a definitive failure -----------------------------------------

func (e *env) paidAndDispatched(user uuid.UUID, k string) string {
	e.t.Helper()
	id, payment := e.awaiting(user, k)
	e.mustDeliver(e.event("payment-service", "PaymentSucceeded", paySucceeded(id, payment, user, payAmount)))
	e.dispatch()
	if o := e.get(id); o["status"] != "Processing" {
		e.t.Fatalf("not processing: %v", o)
	}
	return id
}

func TestSagaRefundPolicy(t *testing.T) {
	e := setup(t)
	user := uuid.New()
	fail := map[string]any{"error": map[string]any{"code": "OPERATOR_UNAVAILABLE", "retryable": false}}

	// Default ceiling 0: every refund waits for one person's approval.
	id := e.paidAndDispatched(user, "r1")
	e.mustDeliver(e.supplierEvent("SupplierOrderFailed", id, fail))
	if o := e.get(id); o["status"] != "SupplierFailed" || o["failure_reason"] != "OPERATOR_UNAVAILABLE" {
		t.Fatalf("after failure: %v", o)
	}
	if n := e.count(`SELECT count(*) FROM refund_approvals WHERE order_id = $1 AND requested_by = 'system' AND status = 'pending'`, id); n != 1 {
		t.Fatalf("approval request: %d", n)
	}
	if strings.Contains(e.types(id), "RefundRequested") {
		t.Fatal("refund sent without approval")
	}
	// Redelivered failure: still one request.
	e.mustDeliver(e.supplierEvent("SupplierOrderFailed", id, fail))
	if n := e.count(`SELECT count(*) FROM refund_approvals WHERE order_id = $1`, id); n != 1 {
		t.Fatalf("duplicate approval requests: %d", n)
	}
	// Nobody may pose as the system to approve its request.
	bad := map[string]any{"admin_id": "System", "reason": "approve myself"}
	if r := e.call("POST", "/internal/v1/orders/"+id+"/refund/approve", e.admin(), bad, key("x1")); r.code != 400 {
		t.Fatalf("admin_id system: %d %v", r.code, r.body)
	}
	r := e.call("POST", "/internal/v1/orders/"+id+"/refund/approve", e.admin(),
		map[string]any{"admin_id": "admin-9", "reason": "checked: top-up not delivered"}, key("x2"))
	if r.code != 200 || r.body["order"].(map[string]any)["status"] != "RefundPending" {
		t.Fatalf("approve: %d %v", r.code, r.body)
	}
	ob := e.outbox(id)
	rr := ob[len(ob)-1]
	if rr.Type != "RefundRequested" || rr.RoutingKey != "order.refund_requested" {
		t.Fatalf("last event: %v", rr.Type)
	}
	rp := rr.Env["payload"].(map[string]any)
	if rp["refund_ref"] != "refund-"+id || rp["actor"] != "admin" || rp["amount"].(map[string]any)["amount"] != float64(payAmount) {
		t.Fatalf("RefundRequested: %v", rp)
	}
	// Refund confirmed by the bank → Refunded; a partial refund is not enough.
	o := e.get(id)
	refund := func(amount int64) events.Envelope {
		return e.event("payment-service", "RefundCompleted", map[string]any{"order_id": id, "payment_id": o["payment_id"],
			"refund_ref": "refund-" + id, "amount": map[string]any{"amount": amount, "currency": "IRR"}})
	}
	e.mustDeliver(refund(payAmount - 1))
	if o := e.get(id); o["status"] != "RefundPending" {
		t.Fatalf("partial refund closed the order: %v", o["status"])
	}
	e.mustDeliver(refund(payAmount))
	if o := e.get(id); o["status"] != "Refunded" {
		t.Fatalf("after refund: %v", o["status"])
	}
	// A refund event naming another payment is dead-lettered.
	if _, err := e.deliver(e.event("payment-service", "RefundCompleted", map[string]any{"order_id": id, "payment_id": uuid.NewString(),
		"amount": map[string]any{"amount": payAmount, "currency": "IRR"}})); !permanent(err) {
		t.Fatalf("refund of another payment: %v", err)
	}

	// Ceiling one rial below the amount: still a person.
	e.svc.AutoRefundMax = payAmount - 1
	id2 := e.paidAndDispatched(user, "r2")
	e.mustDeliver(e.supplierEvent("SupplierOrderFailed", id2, fail))
	if o := e.get(id2); o["status"] != "SupplierFailed" {
		t.Fatalf("over the ceiling refunded automatically: %v", o["status"])
	}

	// Within the ceiling: refunded at once, recorded in the audit log.
	e.svc.AutoRefundMax = payAmount
	id3 := e.paidAndDispatched(user, "r3")
	e.mustDeliver(e.supplierEvent("SupplierOrderFailed", id3, fail))
	if o := e.get(id3); o["status"] != "RefundPending" {
		t.Fatalf("automatic refund: %v", o["status"])
	}
	ob = e.outbox(id3)
	if rp := ob[len(ob)-1].Env["payload"].(map[string]any); ob[len(ob)-1].Type != "RefundRequested" || rp["actor"] != "system" {
		t.Fatalf("automatic RefundRequested: %v", rp)
	}

	au := e.call("GET", "/internal/v1/audit?target_type=order", e.admin(), nil)
	byOrder := map[string][]string{}
	for _, x := range au.body["items"].([]any) {
		m := x.(map[string]any)
		byOrder[m["target_id"].(string)] = append(byOrder[m["target_id"].(string)], m["action"].(string)+"/"+m["actor_id"].(string))
	}
	if got := strings.Join(byOrder[id], ","); got != "refund.approved/admin-9,refund.requested/system" {
		t.Fatalf("audit %s: %s", id, got)
	}
	if got := strings.Join(byOrder[id2], ","); got != "refund.requested/system" {
		t.Fatalf("audit %s: %s", id2, got)
	}
	if got := strings.Join(byOrder[id3], ","); got != "refund.automatic/system" {
		t.Fatalf("audit %s: %s", id3, got)
	}
	if v := e.call("GET", "/internal/v1/audit/verify", e.admin(), nil); v.body["ok"] != true {
		t.Fatalf("audit chain: %v", v.body)
	}
	// The audit log cannot be edited.
	if _, err := e.pool.Exec(context.Background(), `UPDATE admin_audit SET reason = 'x'`); err == nil {
		t.Fatal("audit log was editable")
	}
}

// ---- dispatcher failures ----------------------------------------------------------------

func TestSagaDispatchFailures(t *testing.T) {
	e := setup(t)
	user := uuid.New()
	paid := func(k string) string {
		id, payment := e.awaiting(user, k)
		e.mustDeliver(e.event("payment-service", "PaymentSucceeded", paySucceeded(id, payment, user, payAmount)))
		return id
	}

	// provider-engine down: stays Paid, retried later with backoff.
	id := paid("d1")
	e.provider.mode.Store("down")
	if e.dispatch() != 0 {
		t.Fatal("dispatched while down")
	}
	o := e.get(id)
	if o["status"] != "Paid" || review(o)["dispatch_attempts"] != 1.0 || review(o)["dispatch_error"] == nil {
		t.Fatalf("after failed dispatch: %v", o)
	}
	before := e.provider.submits.Load()
	e.dispatch() // not due yet
	if e.provider.submits.Load() != before {
		t.Fatal("retried before the backoff")
	}
	// Every supplier down: also a wait, never a refund.
	e.provider.mode.Store("noprov")
	e.clock.Add(int64(11 * time.Second))
	e.dispatch()
	if o := e.get(id); o["status"] != "Paid" || review(o)["dispatch_attempts"] != 2.0 {
		t.Fatalf("no provider: %v", o)
	}
	e.provider.mode.Store("accept")
	e.clock.Add(int64(21 * time.Second))
	if e.dispatch() != 1 {
		t.Fatal("not dispatched after recovery")
	}
	if o := e.get(id); o["status"] != "Processing" || review(o)["dispatch_attempts"] != 0.0 {
		t.Fatalf("after recovery: %v", o)
	}

	// Definitive refusal before anything was sent: SupplierFailed + policy.
	id2 := paid("d2")
	e.provider.mode.Store("refuse")
	e.dispatch()
	if o := e.get(id2); o["status"] != "SupplierFailed" || o["failure_reason"] != "PRODUCT_UNAVAILABLE" {
		t.Fatalf("refused: %v", o)
	}
	if n := e.count(`SELECT count(*) FROM refund_approvals WHERE order_id = $1 AND status = 'pending'`, id2); n != 1 {
		t.Fatalf("refund request after refusal: %d", n)
	}

	// 409 from provider-engine: something may be on its way: held.
	id3 := paid("d3")
	e.provider.mode.Store("conflict")
	e.dispatch()
	if o := e.get(id3); o["status"] != "Paid" || review(o)["held_reason"] != "supplier_order_mismatch" {
		t.Fatalf("conflict: %v", o)
	}
	e.provider.mode.Store("accept")
	e.clock.Add(int64(time.Hour))
	if e.dispatch() != 0 {
		t.Fatal("held order dispatched")
	}
}

// ---- unknown and late top-up results -------------------------------------------------------

func TestSagaUnknownAndLateResults(t *testing.T) {
	e := setup(t)
	user := uuid.New()

	// Unknown result: under review, no refund, then the definitive answer.
	id := e.paidAndDispatched(user, "u1")
	e.mustDeliver(e.supplierEvent("SupplierOrderUnderReview", id, map[string]any{"reason": "unknown"}))
	o := e.get(id)
	if o["status"] != "Processing" || o["under_review"] != true || review(o)["supplier_review"] != "unknown" {
		t.Fatalf("under review: %v", o)
	}
	if r := e.call("POST", "/internal/v1/orders/"+id+"/refund", e.admin(), map[string]any{"admin_id": "admin-1", "reason": "customer asked"}, key("u1r")); r.code != 409 {
		t.Fatalf("refund while the top-up is unknown: %d %v", r.code, r.body)
	}
	if r := e.call("GET", "/internal/v1/orders?stuck=true", e.admin(), nil); len(r.body["items"].([]any)) != 1 {
		t.Fatalf("under-review order not in the stuck list: %v", r.body)
	}
	e.mustDeliver(e.supplierEvent("SupplierOrderSucceeded", id, nil))
	if o := e.get(id); o["status"] != "Completed" || o["under_review"] != false {
		t.Fatalf("resolved: %v", o)
	}

	// Success reported after the order was declared failed: held, refund stopped.
	id2 := e.paidAndDispatched(user, "u2")
	e.mustDeliver(e.supplierEvent("SupplierOrderFailed", id2, map[string]any{"error": map[string]any{"code": "TIMEOUT"}}))
	e.mustDeliver(e.supplierEvent("SupplierOrderSucceeded", id2, nil))
	if o := e.get(id2); o["status"] != "SupplierFailed" || review(o)["held_reason"] != "supplier_succeeded_after_failure" {
		t.Fatalf("late success: %v", o)
	}
	if r := e.call("POST", "/internal/v1/orders/"+id2+"/refund/approve", e.admin(),
		map[string]any{"admin_id": "admin-9", "reason": "approve"}, key("u2a")); r.code != 409 || r.errCode() != app.CodeOrderHeld {
		t.Fatalf("refund of a held order: %d %v", r.code, r.body)
	}

	// A supplier event naming another supplier order is dead-lettered.
	id3 := e.paidAndDispatched(user, "u3")
	ev := e.event("provider-engine", "SupplierOrderSucceeded", map[string]any{"order_id": id3,
		"supplier_order_id": uuid.NewString(), "face_value": faceValue})
	if _, err := e.deliver(ev); !permanent(err) {
		t.Fatalf("foreign supplier order: %v", err)
	}
	// Face value differs from the order: held, not completed.
	e.mustDeliver(e.supplierEvent("SupplierOrderSucceeded", id3, map[string]any{"face_value": map[string]any{"amount": 50000, "currency": "AFN"}}))
	if o := e.get(id3); o["status"] != "Processing" || review(o)["held_reason"] != "supplier_face_value_mismatch" {
		t.Fatalf("face value mismatch: %v", o)
	}
}

// ---- admin retry ---------------------------------------------------------------------------

func TestSagaAdminRetry(t *testing.T) {
	e := setup(t)
	user := uuid.New()
	admin := e.admin()
	act := map[string]any{"admin_id": "admin-7", "reason": "operator back online"}
	id := e.paidAndDispatched(user, "t1")
	e.mustDeliver(e.supplierEvent("SupplierOrderFailed", id, map[string]any{"error": map[string]any{"code": "OPERATOR_UNAVAILABLE"}}))

	// A pending refund request blocks a retry (never both).
	if r := e.call("POST", "/internal/v1/orders/"+id+"/retry", admin, act, key("t-a")); r.code != 409 || r.errCode() != app.CodeRefundApprovalOpen {
		t.Fatalf("retry with a pending refund: %d %v", r.code, r.body)
	}
	if r := e.call("POST", "/internal/v1/orders/"+id+"/refund/reject", admin, map[string]any{"admin_id": "admin-8", "reason": "retry first"}, key("t-rj")); r.code != 200 {
		t.Fatalf("reject: %d %v", r.code, r.body)
	}

	// provider-engine does not answer: Processing + retry_pending; asking
	// again reuses the same provider-engine key.
	e.provider.retryMode.Store("down")
	if r := e.call("POST", "/internal/v1/orders/"+id+"/retry", admin, act, key("t-b")); r.code != 503 || r.errCode() != app.CodeRetryNotConfirmed {
		t.Fatalf("retry down: %d %v", r.code, r.body)
	}
	if o := e.get(id); o["status"] != "Processing" || review(o)["retry_pending"] != true || review(o)["retry_count"] != 1.0 {
		t.Fatalf("retry pending: %v", o)
	}
	e.provider.retryMode.Store("accept")
	r := e.call("POST", "/internal/v1/orders/"+id+"/retry", admin, act, key("t-c"))
	if r.code != 200 || r.body["status"] != "Processing" || review(r.body)["retry_pending"] != false {
		t.Fatalf("retry: %d %v", r.code, r.body)
	}
	e.provider.mu.Lock()
	retries := append([]struct{ bearer, key string }{}, e.provider.retries...)
	e.provider.mu.Unlock()
	if len(retries) != 2 || retries[0].key != retries[1].key || retries[0].key != "order-retry-"+id+"-1" {
		t.Fatalf("retry keys: %+v", retries)
	}
	if retries[1].bearer != admin {
		t.Fatal("the admin's own token must be passed on, not order-service's")
	}

	// provider-engine refuses the admin's token: back to SupplierFailed.
	e.mustDeliver(e.supplierEvent("SupplierOrderFailed", id, map[string]any{"error": map[string]any{"code": "OPERATOR_UNAVAILABLE"}}))
	_ = e.call("POST", "/internal/v1/orders/"+id+"/refund/reject", admin, map[string]any{"admin_id": "admin-8", "reason": "retry again"}, key("t-rj2"))
	e.provider.retryMode.Store("forbidden")
	if r := e.call("POST", "/internal/v1/orders/"+id+"/retry", admin, act, key("t-d")); r.code != 403 {
		t.Fatalf("forbidden retry: %d %v", r.code, r.body)
	}
	if o := e.get(id); o["status"] != "SupplierFailed" || review(o)["retry_pending"] != false {
		t.Fatalf("after forbidden retry: %v", o)
	}

	// Concurrent retry and refund approval: exactly one wins.
	e.provider.retryMode.Store("accept")
	id2 := e.paidAndDispatched(user, "t2")
	e.mustDeliver(e.supplierEvent("SupplierOrderFailed", id2, map[string]any{"error": map[string]any{"code": "OPERATOR_UNAVAILABLE"}}))
	var wg sync.WaitGroup
	var approve, retry resp
	wg.Add(2)
	go func() {
		defer wg.Done()
		approve = e.call("POST", "/internal/v1/orders/"+id2+"/refund/approve", admin, map[string]any{"admin_id": "admin-9", "reason": "refund it"}, key("c-a"))
	}()
	go func() {
		defer wg.Done()
		retry = e.call("POST", "/internal/v1/orders/"+id2+"/retry", admin, act, key("c-r"))
	}()
	wg.Wait()
	if (approve.code == 200) == (retry.code == 200) {
		t.Fatalf("both or neither won: approve %d, retry %d", approve.code, retry.code)
	}
	o := e.get(id2)
	refunds := strings.Count(e.types(id2), "RefundRequested")
	if (o["status"] == "RefundPending") != (refunds == 1) || (o["status"] != "RefundPending" && o["status"] != "Processing") {
		t.Fatalf("inconsistent result: %v, %d refunds", o["status"], refunds)
	}
}

// ---- three-way reconciliation ------------------------------------------------------------------

func TestThreeWayReconciliation(t *testing.T) {
	e := setup(t)
	user := uuid.New()
	setPay := func(order string, status string, refunded int64) {
		e.payments.mu.Lock()
		defer e.payments.mu.Unlock()
		it := e.payments.intents[order]
		it["user_id"], it["status"] = user.String(), status
		it["amount"] = map[string]any{"amount": payAmount, "currency": "IRR"}
		it["refunded_amount"] = map[string]any{"amount": refunded, "currency": "IRR"}
	}
	setSup := func(order, status string) {
		e.provider.mu.Lock()
		defer e.provider.mu.Unlock()
		e.provider.orders[order]["status"] = status
	}

	// 1. Clean: completed, paid, topped up.
	ok := e.paidAndDispatched(user, "k1")
	e.mustDeliver(e.supplierEvent("SupplierOrderSucceeded", ok, nil))
	setPay(ok, "succeeded", 0)
	setSup(ok, "succeeded")
	// 2. Topped up and also refunded at the bank.
	both := e.paidAndDispatched(user, "k2")
	e.mustDeliver(e.supplierEvent("SupplierOrderSucceeded", both, nil))
	setPay(both, "refunded", payAmount)
	setSup(both, "succeeded")
	// 3. Paid at the bank, order cancelled and nobody noticed.
	lost, _ := e.awaiting(user, "k3")
	e.exec(`UPDATE orders SET status = 'Cancelled', version = version + 1 WHERE id = $1`, lost)
	setPay(lost, "succeeded", 0)
	// 4. A top-up with no order at all.
	e.provider.mu.Lock()
	ghost := uuid.NewString()
	e.provider.orders[ghost] = map[string]any{"id": uuid.NewString(), "order_id": ghost, "face_value": faceValue, "status": "succeeded"}
	e.provider.mu.Unlock()

	reader := e.token("svc:reader", auth.TypeService, "orders:read")
	now := time.Now().UTC()
	body := map[string]any{"from": now.Add(-time.Hour), "to": now.Add(time.Hour), "admin_id": "admin-3"}
	if r := e.call("POST", "/internal/v1/orders-reconciliation/run", reader, body); r.code != 403 {
		t.Fatalf("reader runs reconciliation: %d", r.code)
	}
	run := e.call("POST", "/internal/v1/orders-reconciliation/run", e.admin(), body)
	if run.code != 200 || run.body["status"] != "completed" || run.body["checked"] != 3.0 {
		t.Fatalf("run: %d %v", run.code, run.body)
	}
	runID := int(run.body["id"].(float64))
	ms := e.call("GET", "/internal/v1/orders-reconciliation/runs/"+itoa(runID)+"/mismatches", reader, nil)
	got := map[string]string{}
	for _, x := range ms.body["items"].([]any) {
		m := x.(map[string]any)
		got[m["order_id"].(string)+"/"+m["kind"].(string)] = m["severity"].(string)
	}
	want := map[string]string{
		both + "/topped_up_and_refunded": "critical",
		lost + "/paid_not_delivered":     "critical",
		ghost + "/topup_without_order":   "critical",
	}
	for k, sev := range want {
		if got[k] != sev {
			t.Fatalf("missing %s (%s); got %v", k, sev, got)
		}
	}
	for k := range got {
		if strings.HasPrefix(k, ok+"/") {
			t.Fatalf("clean order reported: %s", k)
		}
	}
	if len(got) != len(want) {
		t.Fatalf("unexpected mismatches: %v", got)
	}
	if strings.Contains(mustJSON(ms.body), "+93") {
		t.Fatal("recipient number in reconciliation output")
	}
	// Mismatches are append-only.
	if _, err := e.pool.Exec(context.Background(), `DELETE FROM reconciliation_mismatches`); err == nil {
		t.Fatal("mismatches deletable")
	}
	if r := e.call("GET", "/internal/v1/orders-reconciliation/runs", reader, nil); len(r.body["items"].([]any)) != 1 {
		t.Fatalf("runs: %v", r.body)
	}

	// The scheduled run of a day happens once.
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	if _, err := e.svc.Reconcile(context.Background(), day.AddDate(0, 0, -1), day, "schedule", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Reconcile(context.Background(), day.AddDate(0, 0, -1), day, "schedule", ""); !errors.Is(err, app.ErrRunExists) {
		t.Fatalf("second scheduled run: %v", err)
	}

	// A peer that cannot be read fails the run (recorded), never passes it.
	e.payments.down.Store(true)
	r := e.call("POST", "/internal/v1/orders-reconciliation/run", e.admin(), body)
	if r.code != 200 || r.body["status"] != "failed" {
		t.Fatalf("run with payment-service down: %d %v", r.code, r.body)
	}
}

func itoa(n int) string { return strconv.Itoa(n) }

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// A held order is released only by two different people; the request, the
// decision and the release are in the immutable admin audit; the order is
// then movable again. Search by the short reference from the SMS works.
func TestHoldReleaseTakesTwoPeople(t *testing.T) {
	e := setup(t)
	user := uuid.New()
	act := func(path, who, k string) resp {
		return e.call("POST", "/internal/v1/orders/"+path, e.admin(), map[string]any{"admin_id": who, "reason": "checked with the bank"}, key(k))
	}
	free, _ := e.awaiting(user, "h0")
	if r := act(free+"/hold/release", "ops-1", "k0"); r.code != 422 || r.errCode() != app.CodeOrderNotHeld {
		t.Fatalf("release of a free order: %d %v", r.code, r.body)
	}
	id, payment := e.awaiting(user, "h1")
	e.mustDeliver(e.event("payment-service", "PaymentSucceeded", paySucceeded(id, payment, user, payAmount-1000)))
	if review(e.get(id))["held_reason"] != "paid_amount_mismatch" {
		t.Fatal("not held")
	}
	if r := act(id+"/hold/release/approve", "ops-2", "k1"); r.code != 422 || r.errCode() != app.CodeNoPendingApproval {
		t.Fatalf("approve without request: %d %v", r.code, r.body)
	}
	if r := act(id+"/hold/release", "ops-1", "k2"); r.code != 202 || r.body["kind"] != "release_hold" || r.body["status"] != "pending" {
		t.Fatalf("request: %d %v", r.code, r.body)
	}
	if r := act(id+"/hold/release", "ops-3", "k3"); r.code != 409 || r.errCode() != app.CodeApprovalPending {
		t.Fatalf("second request: %d %v", r.code, r.body)
	}
	if r := act(id+"/hold/release/approve", " OPS-1 ", "k4"); r.code != 403 || r.errCode() != app.CodeSameAdmin {
		t.Fatalf("self-approval: %d %v", r.code, r.body)
	}
	if r := act(id+"/hold/release/reject", "ops-2", "k6"); r.code != 200 || review(r.body["order"].(map[string]any))["held_reason"] != "paid_amount_mismatch" {
		t.Fatalf("reject: %d %v", r.code, r.body)
	}
	act(id+"/hold/release", "ops-1", "k7")
	r := act(id+"/hold/release/approve", "fin-1", "k8")
	if r.code != 200 || review(r.body["order"].(map[string]any))["held_reason"] != nil || r.body["request"].(map[string]any)["decided_by"] != "fin-1" {
		t.Fatalf("approve: %d %v", r.code, r.body)
	}
	if n := e.count(`SELECT count(*) FROM admin_audit WHERE target_id = $1 AND action LIKE 'hold.%'`, id); n != 4 {
		t.Fatalf("audit entries: %d", n)
	}
	if n := e.count(`SELECT count(*) FROM refund_approvals WHERE order_id = $1 AND decided_by = requested_by`, id); n != 0 {
		t.Fatal("approver equals requester")
	}
	// Released: the order follows the normal rules again.
	if r := e.call("POST", "/internal/v1/orders/"+id+"/cancel", e.admin(), map[string]any{"admin_id": "ops-1", "reason": "buyer asked"}); r.code != 200 {
		t.Fatalf("cancel after release: %d %v", r.code, r.body)
	}
	lst := e.call("GET", "/internal/v1/approvals?kind=release_hold&order_id="+id, e.admin(), nil)
	if items := lst.body["items"].([]any); lst.code != 200 || len(items) != 2 {
		t.Fatalf("approvals: %d %v", lst.code, lst.body)
	}
	for _, q := range []string{"status=open", "kind=x", "order_id=1"} {
		if r := e.call("GET", "/internal/v1/approvals?"+q, e.admin(), nil); r.code != 400 {
			t.Fatalf("approvals %s: %d", q, r.code)
		}
	}
	if r := e.call("GET", "/internal/v1/approvals", e.token("svc:notification-service", auth.TypeService, "orders:read"), nil); r.code != 403 {
		t.Fatalf("approvals without admin: %d", r.code)
	}
	// Search by full number and by the SMS reference.
	no := e.get(id)["order_no"].(string)
	ref := domain.OrderRef(no)
	for _, s := range []string{no, ref, "%23" + ref, "000" + ref} {
		r := e.call("GET", "/internal/v1/orders?order_no="+s, e.admin(), nil)
		if items := r.body["items"].([]any); r.code != 200 || len(items) != 1 || items[0].(map[string]any)["id"] != id {
			t.Fatalf("search %q: %d %v", s, r.code, r.body)
		}
	}
	if r := e.call("GET", "/internal/v1/orders?order_no=abc", e.admin(), nil); r.code != 400 {
		t.Fatalf("bad search: %d", r.code)
	}
	// Dashboard numbers.
	st := e.call("GET", "/internal/v1/orders-stats?since="+time.Now().Add(-time.Hour).UTC().Format(time.RFC3339), e.admin(), nil)
	if st.code != 200 || st.body["total"] != float64(2) || st.body["by_status"].(map[string]any)["Cancelled"] != float64(1) ||
		st.body["held"] != float64(0) || st.body["pending_approvals"] != float64(0) {
		t.Fatalf("stats: %d %v", st.code, st.body)
	}
	if r := e.call("GET", "/internal/v1/orders-stats?since=2001-01-01T00:00:00Z", e.admin(), nil); r.code != 400 {
		t.Fatalf("stats range: %d", r.code)
	}
}

// A payment the bank captured with another amount holds its order; the only
// way out is a refund of what the bank captured, requested by one admin and
// approved by another. The order is never topped up; the approval checks
// payment-service again; no captured amount, no refund from here.
func TestHeldPaymentRefundTakesTwoPeople(t *testing.T) {
	e := setup(t)
	user := uuid.New()
	act := func(path, who, k string) resp {
		return e.call("POST", "/internal/v1/orders/"+path, e.admin(), map[string]any{"admin_id": who, "reason": "bank captured 1,000 toman less"}, key(k))
	}
	id, payment := e.awaiting(user, "hp1")
	captured := int64(payAmount - 10000)
	setIntent := func(orderID string, fields map[string]any) {
		e.payments.mu.Lock()
		for k, v := range fields {
			e.payments.intents[orderID][k] = v
		}
		e.payments.mu.Unlock()
	}
	setIntent(id, map[string]any{"status": "needs_review", "review_reason": "amount_mismatch",
		"paid_amount": map[string]any{"amount": captured, "currency": "IRR"}})
	// payment-service tells us at once (PaymentHeldForReview): held, not paid.
	held := e.event("payment-service", "PaymentHeldForReview", map[string]any{"order_id": id, "payment_id": payment,
		"user_id": user.String(), "amount": map[string]any{"amount": payAmount, "currency": "IRR"}, "gateway": "mock",
		"review_reason": "amount_mismatch", "paid_amount": map[string]any{"amount": captured, "currency": "IRR"}})
	e.mustDeliver(held)
	if o := e.get(id); review(o)["held_reason"] != "payment_needs_review" || o["status"] != "AwaitingPayment" {
		t.Fatalf("not held: %v", o)
	}
	// From another producer, or for another payment: dead-lettered, no effect.
	forged := e.event("provider-engine", "PaymentHeldForReview", map[string]any{"order_id": id, "payment_id": payment})
	if _, err := e.deliver(forged); err == nil {
		t.Fatal("PaymentHeldForReview from provider-engine accepted")
	}
	// Held: no cancel, no release-and-forget top-up, one requester.
	if r := e.call("POST", "/internal/v1/orders/"+id+"/cancel", e.admin(), map[string]any{"admin_id": "ops-1", "reason": "buyer asked"}); r.code != 409 {
		t.Fatalf("cancel of a held order: %d %v", r.code, r.body)
	}
	if r := act(id+"/hold/release", "ops-1", "r0"); r.code != 422 || r.errCode() != app.CodeHoldNeedsRefund {
		t.Fatalf("plain release of a held payment: %d %v", r.code, r.body)
	}
	if r := act(id+"/refund", "ops-1", "r1"); r.code != 202 || r.body["kind"] != "refund" {
		t.Fatalf("request: %d %v", r.code, r.body)
	}
	if r := act(id+"/refund/approve", "ops-1", "r2"); r.code != 403 || r.errCode() != app.CodeSameAdmin {
		t.Fatalf("self-approval: %d %v", r.code, r.body)
	}
	// payment-service is asked again at approval: unreachable → nothing moves.
	e.payments.down.Store(true)
	if r := act(id+"/refund/approve", "fin-1", "r3"); r.code < 500 {
		t.Fatalf("approval without payment-service: %d %v", r.code, r.body)
	}
	e.payments.down.Store(false)
	r := act(id+"/refund/approve", "fin-1", "r4")
	if r.code != 200 || r.body["order"].(map[string]any)["status"] != "PaymentFailed" || review(r.body["order"].(map[string]any))["held_reason"] != nil {
		t.Fatalf("approve: %d %v", r.code, r.body)
	}
	var amount int64
	var pid string
	if err := e.pool.QueryRow(context.Background(), `SELECT (payload->'payload'->'amount'->>'amount')::bigint, payload->'payload'->>'payment_id'
		FROM outbox WHERE aggregate_id = $1 AND event_type = 'RefundRequested'`, id).Scan(&amount, &pid); err != nil {
		t.Fatal(err)
	}
	if amount != captured || pid != payment {
		t.Fatalf("RefundRequested asks %d for %s, want %d for %s", amount, pid, captured, payment)
	}
	if n := e.count(`SELECT count(*) FROM admin_audit WHERE target_id = $1 AND action IN ('refund.requested', 'refund.approved')`, id); n != 2 {
		t.Fatalf("audit entries: %d", n)
	}
	if n := e.count(`SELECT count(*) FROM order_status_history WHERE order_id = $1 AND to_status IN ('Paid', 'Processing')`, id); n != 0 {
		t.Fatal("a held payment's order moved towards a top-up")
	}

	// Held without a confirmed amount: refused at request time.
	id2, _ := e.awaiting(user, "hp2")
	setIntent(id2, map[string]any{"status": "needs_review", "review_reason": "reference_reused", "paid_amount": nil})
	e.clock.Store(int64(62 * time.Minute))
	_, _ = e.svc.ExpireUnpaid(context.Background())
	if r := act(id2+"/refund", "ops-1", "r5"); r.code != 422 || r.errCode() != app.CodePaidAmountUnknown {
		t.Fatalf("refund with an unknown captured amount: %d %v", r.code, r.body)
	}
}
