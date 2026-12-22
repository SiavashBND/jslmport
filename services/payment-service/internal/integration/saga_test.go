//go:build integration

package integration

// M1.7: refunds requested by order-service (RefundRequested) and the
// nightly reconciliation of our payments against the bank.

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	eventsadapter "github.com/siavashbnd/jslmport/services/payment-service/internal/adapters/events"
	"github.com/siavashbnd/jslmport/shared/go/auth"
	"github.com/siavashbnd/jslmport/shared/go/events"
	"github.com/siavashbnd/jslmport/shared/go/pgxutil"
	"github.com/siavashbnd/jslmport/shared/go/rabbitmq"
)

// paid opens and pays a payment; it returns the ids the refund event needs.
func (e *env) paid() (order, user uuid.UUID, id string) {
	e.t.Helper()
	order, id, redirect := e.newIntent()
	e.do("GET", e.payAt(redirect), "", nil)
	p := e.payment(id)
	if p["status"] != "succeeded" {
		e.t.Fatalf("not paid: %v", p)
	}
	return order, uuid.MustParse(p["user_id"].(string)), id
}

func refundEvent(t *testing.T, producer string, p map[string]any) events.Envelope {
	t.Helper()
	env, err := events.New(context.Background(), producer, "RefundRequested", 1, p["order_id"].(uuid.UUID).String(), p)
	if err != nil {
		t.Fatal(err)
	}
	return env
}

func refundPayload(order, user uuid.UUID, payment string, amount int64, ref string) map[string]any {
	return map[string]any{"refund_ref": ref, "order_id": order, "payment_id": uuid.MustParse(payment), "user_id": user,
		"amount": map[string]any{"amount": amount, "currency": "IRR"}, "reason": "top-up failed", "actor": "system"}
}

// deliver hands an event to the consumer handler exactly like the
// RabbitMQ consumer does (one transaction with processed_events).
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

func (e *env) sendRefunds() {
	e.t.Helper()
	if _, err := e.svc.SendDueRefunds(context.Background(), 50); err != nil {
		e.t.Fatal(err)
	}
}

func refundedEvents(evs []event) int {
	n := 0
	for _, ev := range evs {
		if ev.Type == "RefundCompleted" {
			n++
		}
	}
	return n
}

// A refund requested by order-service is queued in the event's
// transaction, sent by the worker, completed once; the same request again
// (redelivery, or a new event with the same refund_ref) changes nothing.
func TestRefundRequestedQueuedThenSentOnce(t *testing.T) {
	e := setup(t)
	order, user, id := e.paid()
	ev := refundEvent(t, "order-service", refundPayload(order, user, id, payAmount, "refund-"+order.String()))
	if _, err := e.deliver(ev); err != nil {
		t.Fatal(err)
	}
	// Queued only: the bank has not been called inside the consumer.
	if n := e.count(`SELECT count(*) FROM mockgw.refunds`); n != 0 {
		t.Fatalf("bank refunded inside the consumer: %d", n)
	}
	if n := e.count(`SELECT count(*) FROM refunds WHERE status = 'pending' AND requested_by = 'order_event'`); n != 1 {
		t.Fatalf("queued refunds: %d", n)
	}
	e.sendRefunds()
	p := e.payment(id)
	if p["status"] != "refunded" {
		t.Fatalf("after worker: %v", p)
	}
	if dup, err := e.deliver(ev); err != nil || !dup {
		t.Fatalf("redelivery: dup=%v err=%v", dup, err)
	}
	again := refundEvent(t, "order-service", refundPayload(order, user, id, payAmount, "refund-"+order.String()))
	if _, err := e.deliver(again); err != nil {
		t.Fatalf("same refund_ref, new event: %v", err)
	}
	e.sendRefunds()
	if n := e.count(`SELECT count(*) FROM mockgw.refunds`); n != 1 {
		t.Fatalf("bank refunds: %d, want exactly 1", n)
	}
	if n := refundedEvents(e.events(id)); n != 1 {
		t.Fatalf("RefundCompleted events: %d", n)
	}
}

// The bank does not answer: the refund stays pending (never failed, never
// sent twice) and is retried later with the same reference.
func TestRefundBankDownRetriedLater(t *testing.T) {
	e := setup(t)
	order, user, id := e.paid()
	if _, err := e.deliver(refundEvent(t, "order-service", refundPayload(order, user, id, payAmount, "r-"+order.String()))); err != nil {
		t.Fatal(err)
	}
	e.gw.failRefund.Store(true)
	e.sendRefunds()
	if n := e.count(`SELECT count(*) FROM refunds WHERE status = 'pending' AND attempts = 1 AND next_attempt_at > now()`); n != 1 {
		t.Fatal("refund not deferred after the bank failed to answer")
	}
	e.sendRefunds() // not due yet
	if n := e.count(`SELECT attempts FROM refunds`); n != 1 {
		t.Fatalf("retried before its time: attempts %d", n)
	}
	e.gw.failRefund.Store(false)
	e.advance(2 * time.Minute)
	e.sendRefunds()
	if p := e.payment(id); p["status"] != "refunded" {
		t.Fatalf("%v", p)
	}
	if n := e.count(`SELECT count(*) FROM mockgw.refunds`); n != 1 {
		t.Fatalf("bank refunds: %d", n)
	}
}

// Attack: a refund request that names another order's or user's payment,
// asks for more than was paid, or does not come from order-service, moves
// no money.
func TestAttackForgedRefundRequests(t *testing.T) {
	e := setup(t)
	order, user, id := e.paid()

	perm := func(err error) bool {
		var p rabbitmq.PermanentError
		return errors.As(err, &p)
	}
	cases := map[string]events.Envelope{
		"other order":       refundEvent(t, "order-service", refundPayload(uuid.New(), user, id, payAmount, "x1")),
		"other user":        refundEvent(t, "order-service", refundPayload(order, uuid.New(), id, payAmount, "x2")),
		"unknown pay":       refundEvent(t, "order-service", refundPayload(order, user, uuid.NewString(), payAmount, "x3")),
		"not order-service": refundEvent(t, "payment-service", refundPayload(order, user, id, payAmount, "x4")),
	}
	for name, ev := range cases {
		if _, err := e.deliver(ev); !perm(err) {
			t.Errorf("%s: err = %v, want a permanent rejection", name, err)
		}
	}
	// More than was paid: kept on file as a failed refund, nothing sent.
	if _, err := e.deliver(refundEvent(t, "order-service", refundPayload(order, user, id, payAmount+1, "x5"))); err != nil {
		t.Fatal(err)
	}
	// Wrong currency.
	p := refundPayload(order, user, id, payAmount, "x6")
	p["amount"] = map[string]any{"amount": 10, "currency": "USD"}
	if _, err := e.deliver(refundEvent(t, "order-service", p)); !perm(err) {
		t.Errorf("currency: %v", err)
	}
	e.sendRefunds()
	if n := e.count(`SELECT count(*) FROM mockgw.refunds`); n != 0 {
		t.Fatalf("money moved: %d bank refunds", n)
	}
	if n := e.count(`SELECT count(*) FROM refunds WHERE status = 'failed' AND failure_reason = 'exceeds refundable amount'`); n != 1 {
		t.Fatalf("over-refund not on file: %d", n)
	}
	if st := e.payment(id)["status"]; st != "succeeded" {
		t.Fatalf("payment changed: %v", st)
	}
}

// Nightly bank reconciliation finds every kind of difference, stores them
// append-only, and runs once per scheduled night.
func TestBankReconciliationFindsDifferences(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	from := time.Now().Add(-time.Hour)

	_, _, clean := e.paid() // matches the bank
	_, _, short := e.paid()
	_, failedID, failedRedirect := e.newIntent()
	_, _, notPaid := e.paid()
	_, openID, _ := e.newIntent()

	// The bank's records differ from ours in four ways.
	authority := func(id string) string {
		var a string
		if err := e.pool.QueryRow(ctx, `SELECT authority FROM payment_intents WHERE id = $1`, id).Scan(&a); err != nil {
			t.Fatal(err)
		}
		return a
	}
	e.exec(`UPDATE mockgw.sessions SET amount = amount - 1000 WHERE authority = $1`, authority(short))
	e.do("GET", e.act(failedRedirect, "decline").hdr.Get("Location"), "", nil)
	if st := e.payment(failedID)["status"]; st != "failed" {
		t.Fatalf("setup: %v", st)
	}
	e.exec(`UPDATE mockgw.sessions SET status = 'paid', reference = 'LATE1', paid_at = now() WHERE authority = $1`, authority(failedID))
	e.exec(`UPDATE mockgw.sessions SET status = 'declined' WHERE authority = $1`, authority(notPaid))
	e.advance(25 * time.Hour) // the open one is now over a day old

	adminTok := e.token("admin-service", auth.TypeService, "admin")
	r := e.json("POST", "/internal/v1/payments/reconciliation/run", adminTok, map[string]any{
		"from": from.UTC().Format(time.RFC3339), "to": time.Now().Add(time.Hour).UTC().Format(time.RFC3339), "admin_id": "finance-1"})
	if r.code != 200 || r.body["status"] != "completed" || r.body["checked"] != float64(5) {
		t.Fatalf("run: %d %v", r.code, r.body)
	}
	runID := int64(r.body["id"].(float64))
	ms, err := e.svc.RunMismatches(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, m := range ms {
		got[m.PaymentID.String()] = m.Kind
	}
	want := map[string]string{short: "amount_differs", failedID: "paid_at_bank_not_recorded",
		notPaid: "not_paid_at_bank", openID: "still_open"}
	for pid, kind := range want {
		if got[pid] != kind {
			t.Errorf("payment %s: kind %q, want %q (all: %v)", pid, got[pid], kind, got)
		}
	}
	if _, ok := got[clean]; ok || len(got) != 4 {
		t.Fatalf("unexpected findings: %v", got)
	}
	// Findings are evidence: they cannot be edited or deleted.
	for _, sql := range []string{`UPDATE reconciliation_mismatches SET kind = 'ok'`, `DELETE FROM reconciliation_mismatches`,
		`TRUNCATE reconciliation_mismatches`} {
		if _, err := e.pool.Exec(ctx, sql); err == nil || !strings.Contains(err.Error(), "append-only") {
			t.Errorf("%s: %v", sql, err)
		}
	}
	// One scheduled run per night.
	day := time.Now().UTC().Truncate(24 * time.Hour)
	if _, err := e.svc.ReconcileBank(ctx, day.AddDate(0, 0, -1), day, "schedule", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.ReconcileBank(ctx, day.AddDate(0, 0, -1), day, "schedule", ""); err == nil {
		t.Fatal("second scheduled run for the same night was allowed")
	}
	// Reading needs a read scope; running needs admin.
	if r := e.json("POST", "/internal/v1/payments/reconciliation/run", e.svcTok, map[string]any{
		"from": from.UTC().Format(time.RFC3339), "to": time.Now().UTC().Format(time.RFC3339), "admin_id": "x"}); r.code != 403 {
		t.Fatalf("payments:write ran reconciliation: %d", r.code)
	}
	reader := e.token("order-service", auth.TypeService, "payments:read")
	list := e.json("GET", "/internal/v1/payments?limit=2&created_from="+from.UTC().Format(time.RFC3339)+
		"&created_to="+time.Now().Add(time.Hour).UTC().Format(time.RFC3339), reader, nil)
	if list.code != 200 || len(list.body["items"].([]any)) != 2 || list.body["next_cursor"] == nil {
		t.Fatalf("list: %d %v", list.code, list.body)
	}
}

// A payment held because the bank captured another amount is refunded, once
// two people approved it at order-service, for exactly what the bank
// captured: never more, and never when the captured amount is unknown.
func TestHeldPaymentRefundedForWhatTheBankCaptured(t *testing.T) {
	e := setup(t)
	order, id, redirect := e.newIntent()
	callback := e.payAt(redirect, "pay_wrong_amount")
	if cb := e.do("GET", callback, "", nil); cb.code != 302 {
		t.Fatalf("callback: %d", cb.code)
	}
	p := e.payment(id)
	captured := int64(payAmount - 10000)
	if p["status"] != "needs_review" || p["paid_amount"].(map[string]any)["amount"] != float64(captured) {
		t.Fatalf("not held with the captured amount: %v", p)
	}
	user := uuid.MustParse(p["user_id"].(string))

	// The locked amount is more than the bank holds: refused, kept on file.
	if _, err := e.deliver(refundEvent(t, "order-service", refundPayload(order, user, id, payAmount, "too-much-"+order.String()))); err != nil {
		t.Fatal(err)
	}
	if n := e.count(`SELECT count(*) FROM refunds WHERE status = 'failed' AND failure_reason = 'exceeds refundable amount'`); n != 1 {
		t.Fatalf("refund above the captured amount not refused: %d", n)
	}
	// Exactly what was captured: sent once, payment refunded, one event.
	if _, err := e.deliver(refundEvent(t, "order-service", refundPayload(order, user, id, captured, "refund-"+order.String()))); err != nil {
		t.Fatal(err)
	}
	e.sendRefunds()
	if p := e.payment(id); p["status"] != "refunded" || p["refunded_amount"].(map[string]any)["amount"] != float64(captured) {
		t.Fatalf("after refund: %v", p)
	}
	if n := e.count(`SELECT count(*) FROM mockgw.refunds`); n != 1 {
		t.Fatalf("bank refunds: %d", n)
	}
	if n := refundedEvents(e.events(id)); n != 1 {
		t.Fatalf("RefundCompleted events: %d", n)
	}

	// Reconciliation compares a refunded held payment with what the bank
	// captured, not with the locked price: no false difference.
	now := time.Now()
	run, err := e.svc.ReconcileBank(context.Background(), now.Add(-time.Hour), now.Add(time.Hour), "manual", "test")
	if err != nil {
		t.Fatal(err)
	}
	mm, _ := e.svc.RunMismatches(context.Background(), run.ID)
	for _, m := range mm {
		if m.PaymentID != nil && m.PaymentID.String() == id {
			t.Fatalf("false reconciliation difference: %+v", m)
		}
	}

	// Held without a confirmed amount (receipt of another order): nothing
	// goes back automatically.
	_, idA, redirectA := e.newIntent()
	e.do("GET", e.payAt(redirectA), "", nil)
	refA := e.payment(idA)["gateway_reference"].(string)
	orderB, idB, redirectB := e.newIntent()
	callbackB := e.payAt(redirectB)
	e.exec(`UPDATE mockgw.sessions SET reference = $2 WHERE authority = (SELECT authority FROM payment_intents WHERE id = $1)`, idB, refA)
	e.do("GET", callbackB, "", nil)
	pb := e.payment(idB)
	if pb["status"] != "needs_review" {
		t.Fatalf("B not held: %v", pb)
	}
	if _, err := e.deliver(refundEvent(t, "order-service", refundPayload(orderB, uuid.MustParse(pb["user_id"].(string)), idB, 1000, "refund-"+orderB.String()))); err != nil {
		t.Fatal(err)
	}
	if n := e.count(`SELECT count(*) FROM refunds WHERE refund_ref = $1 AND status = 'failed'`, "refund-"+orderB.String()); n != 1 {
		t.Fatal("refund of a held payment with an unconfirmed amount was not refused")
	}
}
