#!/usr/bin/env bash
# M1.7 smoke test against the running stack: the whole saga, end to end,
# with the simulated bank and the simulated suppliers. Run after `make seed`.
#
#   1. paid → handed to provider-engine → topped up → Completed
#   2. payment cancelled at the bank → PaymentFailed, nothing sent
#   3. supplier's answer lost → order under review (no re-send, no refund)
#      → status check finds the top-up → Completed
#   4. supplier refuses → SupplierFailed → refund waits for a person →
#      the admin retries instead (on the other supplier) → Completed
#   5. every supplier refuses → SupplierFailed → refund approved by a second
#      person (never by the system alone) → bank refund → Refunded
#   6. the three-way reconciliation of today finds nothing wrong with these
#
# Steps 4 and 5 follow the running order-service's AUTO_REFUND_MAX_TOMAN:
# an order priced within it is refunded automatically, above it a person
# approves (force either with AUTO_REFUND=1 or AUTO_REFUND=0).
#
# The mock supplier's behaviour comes from the last four digits of the
# recipient number (see provider-engine mockprovider).
set -euo pipefail
cd "$(dirname "$0")/.."
GW=${GW:-http://localhost:8080}
IDENTITY=${IDENTITY:-http://localhost:8101}
ORDERS=${ORDERS:-http://localhost:8104}
PE=${PE:-http://localhost:8106}
COMPOSE="docker compose --env-file .env -f infrastructure/docker/docker-compose.yml"

pass() { printf '  \033[32m✔\033[0m %s\n' "$1"; }
fail() { printf '  \033[31m✘\033[0m %s\n' "$1"; exit 1; }
json() { python3 -c "import json,sys; d=json.load(sys.stdin); print(eval('d'+sys.argv[1]))" "$1"; }
location() { curl -s -o /dev/null -w '%{redirect_url}' "$@"; }
uuid() { python3 -c 'import uuid; print(uuid.uuid4())'; }

echo "saga smoke test (order ↔ payment ↔ provider-engine)"
started=$(date -u +%Y-%m-%dT%H:%M:%SZ)
tok() { $COMPOSE exec -T identity-service /server service-token -sub "$1" -scope "$2" -ttl 15m; }
admin_tok=$(tok smoke-admin-panel admin)
a=(-H "Authorization: Bearer $admin_tok" -H 'content-type: application/json')

login() {
  # shellcheck disable=SC2016  # expanded inside the redis container
  $COMPOSE exec -T redis sh -c 'redis-cli --no-auth-warning -a "$REDIS_PASSWORD" --scan --pattern "rl:*:ip:*" | xargs -r redis-cli --no-auth-warning -a "$REDIS_PASSWORD" del' >/dev/null 2>&1 || true
  local phone otp
  phone="+98912$(printf '%07d' $((RANDOM * 32768 + RANDOM)) | cut -c1-7)"
  curl -fsS -X POST "$IDENTITY/api/v1/auth/otp/request" -H 'content-type: application/json' -d "{\"phone\":\"$phone\"}" >/dev/null
  otp=$(curl -fsS -G "$IDENTITY/internal/v1/dev/sms/last" --data-urlencode "phone=$phone" | json "['text']" | grep -oE '[0-9]{6}' | head -1)
  curl -fsS -X POST "$IDENTITY/api/v1/auth/otp/verify" -H 'content-type: application/json' \
    -d "{\"phone\":\"$phone\",\"code\":\"$otp\",\"device\":{\"device_id\":\"saga-$RANDOM$RANDOM\",\"platform\":\"web\"}}" | json "['access_token']"
}

number() { printf '+93799%02d%s' $((RANDOM % 100)) "$1"; } # last four digits pick the supplier's behaviour

# new_order <access token> <last four digits> → order id
new_order() {
  local tok=$1 msisdn op product quote
  msisdn=$(number "$2")
  op=$(curl -fsS -G "$GW/api/v1/catalog/operators/detect" --data-urlencode "msisdn=$msisdn" | json "['code']")
  product=$(curl -fsS "$GW/api/v1/catalog/products?operator=$op&type=airtime&limit=100" | json "['items'][0]['id']")
  quote=$(curl -fsS -X POST "$GW/api/v1/pricing/quote" -H "Authorization: Bearer $tok" -H 'content-type: application/json' \
    -d "{\"product_id\":\"$product\",\"pay_currency\":\"IRR\"}" | json "['id']")
  curl -fsS -X POST "$GW/api/v1/orders" -H "Authorization: Bearer $tok" -H 'content-type: application/json' \
    -H "Idempotency-Key: saga-$(uuid)" -H "X-Correlation-ID: saga-$2-$RANDOM" \
    -d "{\"quote_id\":\"$quote\",\"recipient_msisdn\":\"$msisdn\"}" | json "['id']"
}

# pay <access token> <order id> <pay|cancel>: through the simulated bank page.
pay() {
  local redirect callback
  redirect=$(curl -fsS -X POST "$GW/api/v1/orders/$2/pay" -H "Authorization: Bearer $1" -H "Idempotency-Key: pay-$2" | json "['redirect_url']")
  callback=$(location -X POST "$redirect" --data-urlencode "action=$3")
  location "$callback" >/dev/null
}

order() { curl -fsS "$ORDERS/internal/v1/orders/$1" "${a[@]}"; }
wait_order() { # id, python condition on d, description
  local o
  for _ in $(seq 1 60); do
    o=$(order "$1")
    if python3 -c "import json,sys; d=json.loads(sys.argv[1]); sys.exit(0 if ($2) else 1)" "$o"; then return 0; fi
    sleep 1
  done
  fail "$3: $(json "['status']" <<<"$o") $(json "['review']" <<<"$o")"
}
timeline() { curl -fsS "$ORDERS/internal/v1/orders/$1/timeline" "${a[@]}" | python3 -c "import json,sys; print('>'.join(e['to_status'] for e in json.load(sys.stdin)['entries']))"; }
sql() {
  # shellcheck disable=SC2016  # $POSTGRES_USER and $2 expand inside the container
  $COMPOSE exec -T postgres sh -c 'psql -U "$POSTGRES_USER" -d "$1" -tAc "$2"' _ "$1" "$2" | tr -d '\r'
}

userA=$(login)
userB=$(login)

# 1. Happy path.
o1=$(new_order "$userA" 5555)
pay "$userA" "$o1" pay
wait_order "$o1" "d['status'] == 'Completed'" "happy path"
[ "$(timeline "$o1")" = "Created>AwaitingPayment>Paid>Processing>Completed" ] && pass "1. paid → sent → topped up → Completed" || fail "timeline: $(timeline "$o1")"
so=$(order "$o1" | json "['provider_request_id']")
[ "$(sql provider "SELECT count(*) FROM mockprov.orders WHERE request_ref LIKE 'TP-$o1-%'")" = 1 ] && pass "   exactly one top-up reached the supplier (supplier order $so)" || fail "supplier requests"
corr=$(sql orders "SELECT count(DISTINCT payload->>'correlation_id') || ' ' || string_agg(event_type, ',' ORDER BY created_at) FROM outbox WHERE aggregate_id = '$o1'")
[ "$corr" = "1 OrderCreated,OrderProcessing,OrderCompleted" ] && pass "   events OrderCreated, OrderProcessing, OrderCompleted share one correlation id" || fail "outbox: $corr"

# 2. Payment cancelled at the bank.
o2=$(new_order "$userA" 5555)
pay "$userA" "$o2" cancel
wait_order "$o2" "d['status'] == 'PaymentFailed'" "payment failure"
[ "$(sql provider "SELECT count(*) FROM supplier_orders WHERE order_id = '$o2'")" = 0 ] && pass "2. cancelled at the bank → PaymentFailed, nothing sent to a supplier" || fail "sent after a failed payment"

# 3. Supplier's answer lost: under review, then resolved by a status check.
o3=$(new_order "$userA" 0002)
pay "$userA" "$o3" pay
wait_order "$o3" "d['under_review'] and d['review']['supplier_review'] in ('unknown','needs_review')" "unknown outcome"
code=$(curl -s -o /dev/null -w '%{http_code}' -X POST "$ORDERS/internal/v1/orders/$o3/refund" "${a[@]}" -H "Idempotency-Key: r3-$o3" -d '{"admin_id":"ops-1","reason":"customer asked"}')
[ "$code" = 409 ] && pass "3. lost answer → under review; refund refused while unknown ($code)" || fail "refund while unknown: $code"
so3=$(order "$o3" | json "['provider_request_id']")
curl -fsS -X POST "$PE/internal/v1/providers/orders/$so3/recheck" "${a[@]}" >/dev/null
wait_order "$o3" "d['status'] == 'Completed' and not d['under_review']" "after status check"
[ "$(sql provider "SELECT count(*) FROM mockprov.orders WHERE request_ref LIKE 'TP-$o3-%'")" = 1 ] && pass "   status check found the top-up → Completed (never sent twice)" || fail "sent twice"

# 4. Supplier refuses; refund waits for a person; the admin retries instead.
o4=$(new_order "$userB" 0001)
if [ -z "${AUTO_REFUND:-}" ]; then
  cap=$(docker inspect "$($COMPOSE ps -q order-service)" --format '{{range .Config.Env}}{{println .}}{{end}}' | sed -n 's/^AUTO_REFUND_MAX_TOMAN=//p')
  price=$(order "$o4" | json "['pay_amount']['amount']")
  AUTO_REFUND=$(( ${cap:-0} * 10 >= price ? 1 : 0 ))
  echo "  (automatic refund ceiling ${cap:-0} toman, order ${price} IRR → AUTO_REFUND=$AUTO_REFUND)"
fi
pay "$userB" "$o4" pay
if [ "$AUTO_REFUND" = 1 ]; then
  wait_order "$o4" "d['status'] == 'Refunded'" "automatic refund after a refusal"
  pass "4. supplier refused → refunded automatically within the ceiling (no retry, no approval)"
else
  wait_order "$o4" "d['status'] == 'SupplierFailed'" "supplier refusal"
  [ "$(sql orders "SELECT requested_by || ' ' || status FROM refund_approvals WHERE order_id = '$o4'")" = "system pending" ] \
    && pass "4. supplier refused → SupplierFailed; refund request waits for approval (above the ceiling)" || fail "approval request"
  code=$(curl -s -o /dev/null -w '%{http_code}' -X POST "$ORDERS/internal/v1/orders/$o4/retry" "${a[@]}" -H "Idempotency-Key: t4-$o4" -d '{"admin_id":"ops-1","reason":"operator back online"}')
  [ "$code" = 409 ] && pass "   retry refused while a refund request is open" || fail "retry with open refund: $code"
  curl -fsS -X POST "$ORDERS/internal/v1/orders/$o4/refund/reject" "${a[@]}" -H "Idempotency-Key: j4-$o4" -d '{"admin_id":"ops-2","reason":"retry on the other supplier"}' >/dev/null
  r=$(curl -fsS -X POST "$ORDERS/internal/v1/orders/$o4/retry" "${a[@]}" -H "Idempotency-Key: t4b-$o4" -d '{"admin_id":"ops-1","reason":"operator back online"}')
  [ "$(json "['status']" <<<"$r")" = Processing ] && pass "   admin retry (admin's own token passed on) → Processing" || fail "retry: $r"
  wait_order "$o4" "d['status'] == 'Completed'" "after retry"
  pass "   topped up by the other supplier → Completed, no refund"
fi

# 5. Every supplier refuses: refund approved by a person, paid back by the bank.
o5=$(new_order "$userB" 0008)
pay "$userB" "$o5" pay
if [ "$AUTO_REFUND" = 1 ]; then
  wait_order "$o5" "d['status'] in ('RefundPending', 'Refunded')" "automatic refund"
  pass "5. all suppliers refused → refunded automatically (within the configured ceiling)"
  [ "$(sql orders "SELECT count(*) FROM refund_approvals WHERE order_id = '$o5'")" = 0 ] && pass "   no approval needed" || fail "approval created"
  want="refund.automatic/system"
else
  wait_order "$o5" "d['status'] == 'SupplierFailed'" "all suppliers refuse"
  code=$(curl -s -o /dev/null -w '%{http_code}' -X POST "$ORDERS/internal/v1/orders/$o5/refund/approve" "${a[@]}" -H "Idempotency-Key: s5-$o5" -d '{"admin_id":"system","reason":"self approval"}')
  [ "$code" = 400 ] && pass "5. all suppliers refused → SupplierFailed; nobody may approve as \"system\" ($code)" || fail "system approval: $code"
  r=$(curl -fsS -X POST "$ORDERS/internal/v1/orders/$o5/refund/approve" "${a[@]}" -H "Idempotency-Key: a5-$o5" -d '{"admin_id":"finance-1","reason":"top-up not delivered"}')
  [ "$(json "['order']['status']" <<<"$r")" = RefundPending ] && pass "   approved by finance-1 → RefundPending, RefundRequested sent" || fail "approve: $r"
  want="refund.requested/system,refund.approved/finance-1"
fi
wait_order "$o5" "d['status'] == 'Refunded'" "refund"
pid5=$(order "$o5" | json "['payment_id']")
[ "$(sql payment "SELECT status FROM payment_intents WHERE id = '$pid5'")" = refunded ] && pass "   bank refunded the payment → Refunded" || fail "payment not refunded"
audit=$(sql orders "SELECT string_agg(action || '/' || actor_id, ',' ORDER BY id) FROM admin_audit WHERE target_id = '$o5'")
[ "$audit" = "$want" ] && pass "   audit log: $audit" || fail "audit: $audit"
[ "$(curl -fsS "$ORDERS/internal/v1/audit/verify" "${a[@]}" | json "['ok']")" = True ] && pass "   audit hash chain verifies" || fail "audit chain broken"

# 6. Three-way reconciliation over this run.
ended=$(date -u -d '+1 minute' +%Y-%m-%dT%H:%M:%SZ)
run=$(curl -fsS -X POST "$ORDERS/internal/v1/orders-reconciliation/run" "${a[@]}" -d "{\"from\":\"$started\",\"to\":\"$ended\",\"admin_id\":\"ops-1\"}")
[ "$(json "['status']" <<<"$run")" = completed ] || fail "reconciliation: $run"
bad=$(curl -fsS "$ORDERS/internal/v1/orders-reconciliation/runs/$(json "['id']" <<<"$run")/mismatches" "${a[@]}" | python3 -c "
import json,sys
ours=set(sys.argv[1:])
print(','.join(m['kind'] for m in json.load(sys.stdin)['items'] if m['order_id'] in ours))" "$o1" "$o2" "$o3" "$o4" "$o5")
[ -z "$bad" ] && pass "6. three-way reconciliation: these 5 orders agree with bank and supplier ($(json "['checked']" <<<"$run") checked)" || fail "mismatches: $bad"

# Logs never carry a full recipient number.
if $COMPOSE logs --since "$started" order-service payment-service provider-engine 2>/dev/null | grep -qE '\+93799[0-9]{6}'; then
  fail "an unmasked recipient number is in the logs"
fi
pass "no unmasked recipient number in the logs"
curl -fsS "$ORDERS/metrics" | grep -q '^order_saga_events_total' && pass "saga metrics exported" || fail "metrics"
echo "saga smoke: OK"
