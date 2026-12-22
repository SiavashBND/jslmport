#!/usr/bin/env bash
# M1.10 end-to-end test of the whole top-up flow against the running stack,
# with the simulated bank, suppliers and SMS. Run after `make up seed`
# (or `make demo`). It is the MVP acceptance check (CLAUDE.md §4 and §10):
#
#   0. happy path: Iranian number signs in, Afghan number is typed, its
#      operator is detected, the price is shown in toman, the buyer pays and
#      gets the "sent" SMS within 60 s; one correlation_id links the order
#      in the logs of every service and in the events
#   1. payment declined / cancelled at the bank → PaymentFailed, buyer told
#   2. the browser never returns from the bank → the verify job settles it
#   3. the same bank callback twice → one payment, one event
#   4. supplier slow or its answer lost → status polling → Completed, sent
#      once. A definitive refusal is never re-sent automatically (security
#      rule 6); an admin may retry it on the other supplier
#   5. every supplier refuses → SupplierFailed → RefundPending → Refunded
#   6. POST /orders again with the same Idempotency-Key → the same order
#   7. expired quote → 422 QUOTE_EXPIRED
#   8. the bank captures another amount → payment and order held at once →
#      refund of what the bank captured, requested by one person and
#      approved by another; never topped up
#
# Also: the database of each service is closed to the others, and no full
# phone number reaches the logs.
set -euo pipefail
cd "$(dirname "$0")/.."
GW=${GW:-http://localhost:8080}
IDENTITY=${IDENTITY:-http://localhost:8101}
ORDERS=${ORDERS:-http://localhost:8104}
PAYMENTS=${PAYMENTS:-http://localhost:8105}
PE=${PE:-http://localhost:8106}
NOTIF=${NOTIF:-http://localhost:8107}
TEMPO=${TEMPO:-http://localhost:3200}
COMPOSE="docker compose --env-file .env -f infrastructure/docker/docker-compose.yml"
passed=0

pass() { printf '  \033[32m✔\033[0m %s\n' "$1"; passed=$((passed + 1)); }
fail() { printf '  \033[31m✘\033[0m %s\n' "$1" >&2; exit 1; }
section() { printf '\n\033[1m%s\033[0m\n' "$1"; }
json() { python3 -c "import json,sys; d=json.load(sys.stdin); print(eval('d'+sys.argv[1]))" "$1"; }
location() { curl -s -o /dev/null -w '%{redirect_url}' "$@"; }
uuid() { python3 -c 'import uuid; print(uuid.uuid4())'; }
mask() { printf '%s***%s' "${1:0:6}" "${1: -4}"; }
sql() {
  # shellcheck disable=SC2016  # $POSTGRES_USER and $2 expand inside the container
  $COMPOSE exec -T postgres sh -c 'psql -U "$POSTGRES_USER" -d "$1" -tAc "$2"' _ "$1" "$2" | tr -d '\r'
}

echo "end-to-end top-up test (M1.10)"
started=$(date -u +%Y-%m-%dT%H:%M:%SZ)
tok() { $COMPOSE exec -T identity-service /server service-token -sub "$1" -scope "$2" -ttl 30m; }
admin_tok=$(tok e2e-admin-panel admin)
a=(-H "Authorization: Bearer $admin_tok" -H 'content-type: application/json')

# login → access token of a new buyer with an Iranian number (phone in $buyer_phone)
login() {
  # shellcheck disable=SC2016  # expanded inside the redis container
  $COMPOSE exec -T redis sh -c 'redis-cli --no-auth-warning -a "$REDIS_PASSWORD" --scan --pattern "rl:*:ip:*" | xargs -r redis-cli --no-auth-warning -a "$REDIS_PASSWORD" del' >/dev/null 2>&1 || true
  local otp
  buyer_phone="+98912$(printf '%07d' $((RANDOM * 32768 + RANDOM)) | cut -c1-7)"
  curl -fsS -X POST "$AUTH/api/v1/auth/otp/request" -H 'content-type: application/json' -d "{\"phone\":\"$buyer_phone\"}" >/dev/null
  otp=$(curl -fsS -G "$IDENTITY/internal/v1/dev/sms/last" --data-urlencode "phone=$buyer_phone" | json "['text']" | grep -oE '[0-9]{6}' | head -1)
  buyer_token=$(curl -fsS -X POST "$AUTH/api/v1/auth/otp/verify" -H 'content-type: application/json' \
    -d "{\"phone\":\"$buyer_phone\",\"code\":\"$otp\",\"device\":{\"device_id\":\"e2e-$RANDOM$RANDOM\",\"platform\":\"web\"}}" | json "['access_token']")
}

number() { printf '+9379%03d%s' $((RANDOM % 1000)) "$1"; } # Roshan; the last four digits pick the mock supplier's behaviour

# quote_for <token> <msisdn> → sets $operator $product $quote $quote_toman
quote_for() {
  local q
  operator=$(curl -fsS -G "$GW/api/v1/catalog/operators/detect" --data-urlencode "msisdn=$2" | json "['code']")
  product=$(curl -fsS "$GW/api/v1/catalog/products?operator=$operator&type=airtime&limit=100" | json "['items'][0]['id']")
  q=$(curl -fsS -X POST "$GW/api/v1/pricing/quote" -H "Authorization: Bearer $1" -H 'content-type: application/json' \
    -d "{\"product_id\":\"$product\",\"pay_currency\":\"IRR\"}")
  quote=$(json "['id']" <<<"$q")
  quote_toman=$(( $(json "['pay_amount']['amount']" <<<"$q") / 10 ))
}

# new_order <token> <last four digits> [idempotency key] → order id (msisdn in $recipient)
new_order() {
  recipient=$(number "$2")
  quote_for "$1" "$recipient"
  curl -fsS -X POST "$GW/api/v1/orders" -H "Authorization: Bearer $1" -H 'content-type: application/json' \
    -H "Idempotency-Key: ${3:-e2e-$(uuid)}" -d "{\"quote_id\":\"$quote\",\"recipient_msisdn\":\"$recipient\"}" | json "['id']"
}

# pay <token> <order id> <pay|cancel|decline|pay_no_return|pay_wrong_amount> → the bank page's
# callback URL (empty when the browser "closed"); the browser follows it unless NO_FOLLOW=1.
pay() {
  local redirect callback
  redirect=$(curl -fsS -X POST "$GW/api/v1/orders/$2/pay" -H "Authorization: Bearer $1" -H "Idempotency-Key: pay-$2" | json "['redirect_url']")
  callback=$(location -X POST "$redirect" --data-urlencode "action=$3")
  if [ -n "$callback" ] && [ "${NO_FOLLOW:-0}" != 1 ]; then location "$callback" >/dev/null; fi
  printf '%s' "$callback"
}

order() { curl -fsS "$ORDERS/internal/v1/orders/$1" "${a[@]}"; }
payment() { curl -fsS "$PAYMENTS/internal/v1/payments/$1" "${a[@]}"; }
wait_order() { # id, python condition on d, description, [seconds]
  local o
  for _ in $(seq 1 "${4:-60}"); do
    o=$(order "$1")
    if python3 -c "import json,sys; d=json.loads(sys.argv[1]); sys.exit(0 if ($2) else 1)" "$o"; then return 0; fi
    sleep 1
  done
  fail "$3: $(json "['status']" <<<"$o") $(json "['review']" <<<"$o")"
}
timeline() { curl -fsS "$ORDERS/internal/v1/orders/$1/timeline" "${a[@]}" | python3 -c "import json,sys; print('>'.join(e['to_status'] for e in json.load(sys.stdin)['entries']))"; }
# sms_sent <order id> <template> → seconds from the order's creation to the SMS being sent ("" if none)
sms_sent() {
  curl -fsS "$NOTIF/internal/v1/notifications?order_id=$1" "${a[@]}" | python3 -c "
import json,sys
from datetime import datetime
items=[n for n in json.load(sys.stdin)['items'] if n['template']==sys.argv[1] and n['status']=='sent']
if items:
    t=lambda s: datetime.fromisoformat(s.replace('Z','+00:00'))
    print(round((t(items[0]['sent_at'])-t(sys.argv[2])).total_seconds(),1))" "$2" "$(order "$1" | json "['created_at']")"
}
wait_sms() { # order id, template, description, seconds
  local s
  for _ in $(seq 1 "${4:-60}"); do
    s=$(sms_sent "$1" "$2")
    if [ -n "$s" ]; then printf '%s' "$s"; return 0; fi
    sleep 1
  done
  fail "$3: no $2 SMS"
}

AUTH=$GW
login
buyer=$buyer_token
pass "buyer signed in through the gateway with an Iranian number $(mask "$buyer_phone") (OTP)"
# The gateway allows 3 OTP requests per IP in a burst: the other test buyers
# sign in at identity-service directly (same code path behind the gateway).
AUTH=$IDENTITY

# ---------------------------------------------------------------------------
section "0. happy path"
t0=$(date +%s)
recipient=$(number 5555)
quote_for "$buyer" "$recipient"
pass "Afghan number $(mask "$recipient") → operator $operator; price $(printf "%'d" "$quote_toman") toman (quote, 10 minutes)"
o0=$(curl -fsS -X POST "$GW/api/v1/orders" -H "Authorization: Bearer $buyer" -H 'content-type: application/json' \
  -H "Idempotency-Key: e2e-$(uuid)" -d "{\"quote_id\":\"$quote\",\"recipient_msisdn\":\"$recipient\"}" | json "['id']")
pay "$buyer" "$o0" pay >/dev/null
wait_order "$o0" "d['status'] == 'Completed'" "happy path"
[ "$(timeline "$o0")" = "Created>AwaitingPayment>Paid>Processing>Completed" ] && pass "paid at the bank → verified server to server → sent to the supplier → Completed" || fail "timeline: $(timeline "$o0")"
secs=$(wait_sms "$o0" order_completed "completion SMS" 60) || exit 1
elapsed=$(( $(date +%s) - t0 ))
python3 -c "import sys; sys.exit(0 if float(sys.argv[1]) <= 60 else 1)" "$secs" && pass "\"sent\" SMS to the buyer ${secs}s after the order (whole run ${elapsed}s, limit 60s)" || fail "SMS after ${secs}s"
text=$(curl -fsS -G "$NOTIF/internal/v1/dev/sms" "${a[@]}" --data-urlencode "phone=$buyer_phone" | python3 -c "import json,sys; i=json.load(sys.stdin)['items']; print(i[0]['text'] if i else '')")
pass "   SMS text: $text"
[ "$(sql provider "SELECT count(*) FROM mockprov.orders WHERE request_ref LIKE 'TP-$o0-%'")" = 1 ] && pass "exactly one top-up reached the supplier" || fail "supplier requests"
corr=$(order "$o0" | json "['correlation_id']")
pid0=$(order "$o0" | json "['payment_id']")
so0=$(order "$o0" | json "['provider_request_id']")
[ "$(sql payment "SELECT correlation_id FROM payment_intents WHERE id = '$pid0'")" = "$corr" ] \
  && [ "$(sql provider "SELECT correlation_id FROM supplier_orders WHERE id = '$so0'")" = "$corr" ] \
  && pass "order, payment and supplier order are linked and share correlation_id $corr" || fail "correlation id differs across services"
sleep 2
missing=""
for svc in order-service payment-service provider-engine notification-service; do
  $COMPOSE logs --since "$started" "$svc" 2>/dev/null | grep -q "\"correlation_id\":\"$corr\"" || missing="$missing $svc"
done
[ -z "$missing" ] && pass "the correlation_id is in the logs of order, payment, provider-engine and notification" || fail "correlation id missing in logs of:$missing"
evs=$(sql orders "SELECT count(DISTINCT payload->>'correlation_id') FROM outbox WHERE aggregate_id = '$o0'")/$(sql payment "SELECT count(DISTINCT payload->>'correlation_id') FROM outbox WHERE aggregate_id = '$pid0'")
[ "$evs" = "1/1" ] && pass "every event of the order and of its payment carries it" || fail "events: $evs"
trace=$(sql orders "SELECT split_part(payload->>'trace_parent', '-', 2) FROM outbox WHERE aggregate_id = '$o0' AND event_type = 'OrderCompleted'")
if [ -n "$trace" ] && services=$(curl -fsS "$TEMPO/api/traces/$trace" 2>/dev/null | python3 -c "
import json,sys
d=json.load(sys.stdin)
names=set()
for b in d.get('batches', d.get('resourceSpans', [])):
    for a in b.get('resource', {}).get('attributes', []):
        if a['key']=='service.name': names.add(a['value'].get('stringValue'))
print(','.join(sorted(n for n in names if n)))"); then
  [ -n "$services" ] && pass "trace $trace in Tempo spans: $services" || echo "  · trace $trace not (yet) in Tempo"
else
  echo "  · Tempo not reachable at $TEMPO: trace not checked"
fi

# ---------------------------------------------------------------------------
section "1. payment declined or cancelled at the bank"
login; buyer=$buyer_token # a new buyer per scenario: at most 3 orders per buyer within minutes (risk rule)
o1=$(new_order "$buyer" 5555)
pay "$buyer" "$o1" decline >/dev/null
wait_order "$o1" "d['status'] == 'PaymentFailed'" "declined payment"
[ "$(sql provider "SELECT count(*) FROM supplier_orders WHERE order_id = '$o1'")" = 0 ] && pass "declined by the bank → PaymentFailed; nothing sent to a supplier" || fail "sent after a failed payment"
s=$(wait_sms "$o1" payment_failed "payment failed SMS" 30) || exit 1; pass "   buyer told by SMS (${s}s)"
o1b=$(new_order "$buyer" 5555)
pay "$buyer" "$o1b" cancel >/dev/null
wait_order "$o1b" "d['status'] == 'PaymentFailed'" "cancelled payment"
pass "cancelled on the bank page → PaymentFailed"

# ---------------------------------------------------------------------------
section "2. the browser never comes back from the bank"
login; buyer=$buyer_token # a new buyer per scenario: at most 3 orders per buyer within minutes (risk rule)
after=$(docker inspect "$($COMPOSE ps -q payment-service)" --format '{{range .Config.Env}}{{println .}}{{end}}' | sed -n 's/^VERIFY_AFTER=//p')
o2=$(new_order "$buyer" 5555)
[ -z "$(pay "$buyer" "$o2" pay_no_return)" ] || fail "callback URL returned"
pid2=$(order "$o2" | json "['payment_id']")
[ "$(payment "$pid2" | json "['status']")" = redirected ] && pass "paid at the bank, no callback: payment still open, order AwaitingPayment" || fail "settled without a callback"
echo "  (verify job checks open payments after ${after:-15m}; waiting)"
wait_order "$o2" "d['status'] in ('Paid', 'Processing', 'Completed')" "verify job" 240
wait_order "$o2" "d['status'] == 'Completed'" "after verify job"
pass "the verify job asked the bank, found it paid → Paid → Completed"

# ---------------------------------------------------------------------------
section "3. the same bank callback twice"
login; buyer=$buyer_token # a new buyer per scenario: at most 3 orders per buyer within minutes (risk rule)
o3=$(new_order "$buyer" 5555)
cb=$(NO_FOLLOW=1 pay "$buyer" "$o3" pay)
for _ in 1 2 3; do location "$cb" >/dev/null; done
wait_order "$o3" "d['status'] == 'Completed'" "after duplicate callbacks"
pid3=$(order "$o3" | json "['payment_id']")
[ "$(sql payment "SELECT count(*) FROM outbox WHERE aggregate_id = '$pid3' AND event_type = 'PaymentSucceeded'")" = 1 ] \
  && [ "$(sql orders "SELECT count(*) FROM order_status_history WHERE order_id = '$o3' AND to_status = 'Paid'")" = 1 ] \
  && [ "$(sql provider "SELECT count(*) FROM mockprov.orders WHERE request_ref LIKE 'TP-$o3-%'")" = 1 ] \
  && pass "callback 3 times → one PaymentSucceeded, one Paid, one top-up" || fail "duplicate callback had a second effect"

# ---------------------------------------------------------------------------
section "4. supplier slow, or its answer lost"
login; buyer=$buyer_token # a new buyer per scenario: at most 3 orders per buyer within minutes (risk rule)
o4=$(new_order "$buyer" 0004)
pay "$buyer" "$o4" pay >/dev/null
wait_order "$o4" "d['status'] == 'Processing'" "slow supplier"
wait_order "$o4" "d['status'] == 'Completed'" "slow supplier finished" 90
pass "supplier still processing → status polled → Completed"
o4b=$(new_order "$buyer" 0002)
pay "$buyer" "$o4b" pay >/dev/null
wait_order "$o4b" "d['under_review'] and d['review']['supplier_review'] in ('unknown','needs_review')" "unknown outcome"
code=$(curl -s -o /dev/null -w '%{http_code}' -X POST "$ORDERS/internal/v1/orders/$o4b/retry" "${a[@]}" -H "Idempotency-Key: r4-$o4b" -d '{"admin_id":"ops-1","reason":"try again please"}')
[ "$code" = 409 ] && pass "answer lost (timeout) → under review; no second top-up allowed while unknown ($code)" || fail "retry while unknown: $code"
so4=$(order "$o4b" | json "['provider_request_id']")
curl -fsS -X POST "$PE/internal/v1/providers/orders/$so4/recheck" "${a[@]}" >/dev/null
wait_order "$o4b" "d['status'] == 'Completed' and not d['under_review']" "after status check"
[ "$(sql provider "SELECT count(*) FROM mockprov.orders WHERE request_ref LIKE 'TP-$o4b-%'")" = 1 ] && pass "status check found the top-up → Completed, sent once" || fail "sent twice"

# ---------------------------------------------------------------------------
section "5. every supplier refuses"
login; buyer=$buyer_token # a new buyer per scenario: at most 3 orders per buyer within minutes (risk rule)
o5=$(new_order "$buyer" 0008)
pay "$buyer" "$o5" pay >/dev/null
wait_order "$o5" "d['status'] in ('SupplierFailed', 'RefundPending', 'Refunded')" "all suppliers refuse"
if [ "$(order "$o5" | json "['status']")" = SupplierFailed ]; then
  r=$(curl -fsS -X POST "$ORDERS/internal/v1/orders/$o5/refund/approve" "${a[@]}" -H "Idempotency-Key: a5-$o5" -d '{"admin_id":"finance-1","reason":"top-up not delivered"}')
  [ "$(json "['order']['status']" <<<"$r")" = RefundPending ] || fail "approve: $r"
  how="approved by a second person (above the automatic ceiling)"
else
  how="automatically (within the configured ceiling)"
fi
wait_order "$o5" "d['status'] == 'Refunded'" "refund"
[ "$(timeline "$o5" | grep -o 'SupplierFailed>RefundPending>Refunded')" = "SupplierFailed>RefundPending>Refunded" ] \
  && pass "SupplierFailed → RefundPending → Refunded, $how" || fail "timeline: $(timeline "$o5")"
pid5=$(order "$o5" | json "['payment_id']")
[ "$(payment "$pid5" | json "['status']")" = refunded ] && pass "   the bank refunded the payment" || fail "payment not refunded"
s=$(wait_sms "$o5" refund_completed "refund SMS" 60) || exit 1; pass "   buyer told by SMS"

# ---------------------------------------------------------------------------
section "6. the same order request twice"
login; buyer=$buyer_token # a new buyer per scenario: at most 3 orders per buyer within minutes (risk rule)
key="e2e-$(uuid)"
recipient=$(number 5555)
quote_for "$buyer" "$recipient"
body="{\"quote_id\":\"$quote\",\"recipient_msisdn\":\"$recipient\"}"
r1=$(curl -fsS -D - -X POST "$GW/api/v1/orders" -H "Authorization: Bearer $buyer" -H 'content-type: application/json' -H "Idempotency-Key: $key" -d "$body")
r2=$(curl -fsS -D - -X POST "$GW/api/v1/orders" -H "Authorization: Bearer $buyer" -H 'content-type: application/json' -H "Idempotency-Key: $key" -d "$body")
id1=$(sed -n '/^\r\?$/,$p' <<<"$r1" | json "['id']")
id2=$(sed -n '/^\r\?$/,$p' <<<"$r2" | json "['id']")
[ "$id1" = "$id2" ] && grep -qi '^idempotency-replayed: true' <<<"$r2" && pass "same Idempotency-Key → the same order ($id1), marked replayed" || fail "second order: $id1 vs $id2"
code=$(curl -s -o /dev/null -w '%{http_code}' -X POST "$GW/api/v1/orders" -H "Authorization: Bearer $buyer" -H 'content-type: application/json' \
  -H "Idempotency-Key: $key" -d "{\"quote_id\":\"$quote\",\"recipient_msisdn\":\"$(number 5555)\"}")
[ "$code" = 409 ] && pass "same key with another body → 409" || fail "key reuse with another body: $code"

# ---------------------------------------------------------------------------
section "7. expired quote"
login; buyer=$buyer_token # a new buyer per scenario: at most 3 orders per buyer within minutes (risk rule)
recipient=$(number 5555)
quote_for "$buyer" "$recipient"
sql pricing "UPDATE quotes SET expires_at = now() - interval '1 second' WHERE id = '$quote'" >/dev/null # the 10 minutes, fast-forwarded
r=$(curl -s -w '\n%{http_code}' -X POST "$GW/api/v1/orders" -H "Authorization: Bearer $buyer" -H 'content-type: application/json' \
  -H "Idempotency-Key: e2e-$(uuid)" -d "{\"quote_id\":\"$quote\",\"recipient_msisdn\":\"$recipient\"}")
[ "$(tail -1 <<<"$r")" = 422 ] && [ "$(head -1 <<<"$r" | json "['error']['code']")" = QUOTE_EXPIRED ] && pass "quote past its 10 minutes → 422 QUOTE_EXPIRED, no order" || fail "expired quote: $r"

# ---------------------------------------------------------------------------
section "8. the bank captures another amount than the price"
login; buyer=$buyer_token # a new buyer per scenario: at most 3 orders per buyer within minutes (risk rule)
o8=$(new_order "$buyer" 5555)
pay "$buyer" "$o8" pay_wrong_amount >/dev/null
wait_order "$o8" "d['review']['held_reason'] == 'payment_needs_review'" "held payment" 20
pid8=$(order "$o8" | json "['payment_id']")
p8=$(payment "$pid8")
locked=$(json "['amount']['amount']" <<<"$p8")
captured=$(json "['paid_amount']['amount']" <<<"$p8")
[ "$(json "['status']" <<<"$p8")" = needs_review ] && [ "$(order "$o8" | json "['status']")" = AwaitingPayment ] \
  && pass "bank took $(printf "%'d" $((captured / 10))) instead of $(printf "%'d" $((locked / 10))) toman → payment held, order held at once (not paid)" || fail "not held"
[ "$(sql provider "SELECT count(*) FROM supplier_orders WHERE order_id = '$o8'")" = 0 ] && pass "   nothing sent to a supplier" || fail "topped up a held payment"
code=$(curl -s -o /dev/null -w '%{http_code}' -X POST "$ORDERS/internal/v1/orders/$o8/hold/release" "${a[@]}" -H "Idempotency-Key: h8-$o8" -d '{"admin_id":"ops-1","reason":"looks fine to me"}')
[ "$code" = 422 ] && pass "   a plain release is refused (422 HOLD_NEEDS_REFUND): released, it could be cancelled with the money still at the bank" || fail "release of a held payment: $code"
r=$(curl -fsS -X POST "$ORDERS/internal/v1/orders/$o8/refund" "${a[@]}" -H "Idempotency-Key: q8-$o8" -d '{"admin_id":"ops-1","reason":"bank took another amount"}')
[ "$(json "['status']" <<<"$r")" = pending ] && pass "operations (ops-1) asks for the refund; it waits for a second person" || fail "refund request: $r"
code=$(curl -s -o /dev/null -w '%{http_code}' -X POST "$ORDERS/internal/v1/orders/$o8/refund/approve" "${a[@]}" -H "Idempotency-Key: s8-$o8" -d '{"admin_id":"ops-1","reason":"approving my own"}')
[ "$code" = 403 ] && pass "   the requester cannot approve it ($code SAME_ADMIN_NOT_ALLOWED)" || fail "self-approval: $code"
r=$(curl -fsS -X POST "$ORDERS/internal/v1/orders/$o8/refund/approve" "${a[@]}" -H "Idempotency-Key: a8-$o8" -d '{"admin_id":"finance-1","reason":"checked with the bank"}')
[ "$(json "['order']['status']" <<<"$r")" = PaymentFailed ] && pass "   finance-1 approves → PaymentFailed, hold lifted, refund requested" || fail "approve: $r"
for _ in $(seq 1 60); do [ "$(payment "$pid8" | json "['status']")" = refunded ] && break; sleep 1; done
p8=$(payment "$pid8")
[ "$(json "['status']" <<<"$p8")" = refunded ] && [ "$(json "['refunded_amount']['amount']" <<<"$p8")" = "$captured" ] \
  && pass "   the bank refunded exactly what it took ($(printf "%'d" $((captured / 10))) toman)" || fail "refund: $p8"
audit=$(sql orders "SELECT string_agg(action || '/' || actor_id, ',' ORDER BY id) FROM admin_audit WHERE target_id = '$o8'")
[ "$audit" = "refund.requested/ops-1,refund.approved/finance-1" ] && pass "   audit log: $audit" || fail "audit: $audit"
s=$(wait_sms "$o8" refund_completed "refund SMS" 60) || exit 1; pass "   buyer told by SMS that the money is back"

# ---------------------------------------------------------------------------
section "reconciliation, isolation, logs"
ended=$(date -u -d '+1 minute' +%Y-%m-%dT%H:%M:%SZ)
run=$(curl -fsS -X POST "$ORDERS/internal/v1/orders-reconciliation/run" "${a[@]}" -d "{\"from\":\"$started\",\"to\":\"$ended\",\"admin_id\":\"ops-1\"}")
[ "$(json "['status']" <<<"$run")" = completed ] || fail "reconciliation: $run"
bad=$(curl -fsS "$ORDERS/internal/v1/orders-reconciliation/runs/$(json "['id']" <<<"$run")/mismatches" "${a[@]}" | python3 -c "
import json,sys
ours=set(sys.argv[1:])
print(','.join(m['order_id'][:8]+':'+m['kind'] for m in json.load(sys.stdin)['items'] if m['order_id'] in ours))" "$o0" "$o1" "$o2" "$o3" "$o4" "$o4b" "$o5" "$o8")
[ -z "$bad" ] && pass "three-way reconciliation: this run's orders agree with bank and supplier" || fail "mismatches: $bad"
scripts/check_db_isolation.sh >/dev/null 2>&1 && pass "no service can open another service's database" || fail "database isolation (scripts/check_db_isolation.sh)"
if $COMPOSE logs --since "$started" 2>/dev/null | grep -qE '\+9379[0-9]{7}|\+98912[0-9]{7}'; then
  fail "a full phone number is in the logs"
fi
pass "no full phone number in any log"

printf '\n\033[32mend-to-end: %d checks passed\033[0m\n' "$passed"
