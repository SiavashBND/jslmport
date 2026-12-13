#!/usr/bin/env bash
# M1.4 smoke test against the running stack: a logged-in user turns a quote
# into an order through the gateway (order-service consumes the quote in
# pricing-service with its own service account), the request is idempotent,
# and the order has a timeline and an OrderCreated event in its outbox.
# Run after `make seed`.
set -euo pipefail
cd "$(dirname "$0")/.."
GW=${GW:-http://localhost:8080}
IDENTITY=${IDENTITY:-http://localhost:8101}
ORDERS=${ORDERS:-http://localhost:8104}
COMPOSE="docker compose --env-file .env -f infrastructure/docker/docker-compose.yml"

pass() { printf '  \033[32m✔\033[0m %s\n' "$1"; }
fail() { printf '  \033[31m✘\033[0m %s\n' "$1"; exit 1; }
json() { python3 -c "import json,sys; d=json.load(sys.stdin); print(eval('d'+sys.argv[1]))" "$1"; }

echo "order-service smoke test"

# shellcheck disable=SC2016  # expanded inside the redis container
$COMPOSE exec -T redis sh -c 'redis-cli --no-auth-warning -a "$REDIS_PASSWORD" --scan --pattern "rl:*:ip:*" | xargs -r redis-cli --no-auth-warning -a "$REDIS_PASSWORD" del' >/dev/null 2>&1 || true
phone="+98912$(printf '%07d' $((RANDOM * 32768 + RANDOM)) | cut -c1-7)"
curl -fsS -X POST "$IDENTITY/api/v1/auth/otp/request" -H 'content-type: application/json' -d "{\"phone\":\"$phone\"}" >/dev/null
otp=$(curl -fsS -G "$IDENTITY/internal/v1/dev/sms/last" --data-urlencode "phone=$phone" | json "['text']" | grep -oE '[0-9]{6}' | head -1)
access=$(curl -fsS -X POST "$IDENTITY/api/v1/auth/otp/verify" -H 'content-type: application/json' \
  -d "{\"phone\":\"$phone\",\"code\":\"$otp\",\"device\":{\"device_id\":\"smoke-$RANDOM$RANDOM\",\"platform\":\"web\"}}" | json "['access_token']")
auth=(-H "Authorization: Bearer $access" -H 'content-type: application/json')
pass "logged in as ${phone:0:6}***${phone: -4}"

recipient="+93799$(printf '%06d' $((RANDOM * 32768 + RANDOM)) | cut -c1-6)"
op=$(curl -fsS -G "$GW/api/v1/catalog/operators/detect" --data-urlencode "msisdn=$recipient" | json "['code']")
product=$(curl -fsS "$GW/api/v1/catalog/products?operator=$op&type=airtime&limit=100" | json "['items'][0]['id']")
quote=$(curl -fsS -X POST "$GW/api/v1/pricing/quote" "${auth[@]}" -d "{\"product_id\":\"$product\",\"pay_currency\":\"IRR\"}" | json "['id']")
pass "recipient ${recipient:0:6}***${recipient: -4} is $op; quote issued"

code=$(curl -s -o /dev/null -w '%{http_code}' -X POST "$GW/api/v1/orders" "${auth[@]}" -d "{\"quote_id\":\"$quote\",\"recipient_msisdn\":\"$recipient\"}")
[ "$code" = 400 ] && pass "order without Idempotency-Key -> 400" || fail "missing key returned $code"

key="smoke-$(date +%s)-$RANDOM"
cid="smoke-corr-$RANDOM"
body="{\"quote_id\":\"$quote\",\"recipient_msisdn\":\"$recipient\"}"
order=$(curl -fsS -X POST "$GW/api/v1/orders" "${auth[@]}" -H "Idempotency-Key: $key" -H "X-Correlation-ID: $cid" -d "$body")
id=$(json "['id']" <<<"$order")
[ "$(json "['status']" <<<"$order")" = Created ] && pass "order $(json "['order_no']" <<<"$order") created, $(printf "%'d" $(( $(json "['pay_amount']['amount']" <<<"$order") / 10 ))) toman (price snapshot from the quote)" || fail "create: $order"

again=$(curl -fsS -D - -o /dev/null -X POST "$GW/api/v1/orders" "${auth[@]}" -H "Idempotency-Key: $key" -d "$body" | tr -d '\r')
grep -qi '^idempotency-replayed: true' <<<"$again" && pass "same Idempotency-Key -> same order (replayed)" || fail "replay: $again"

code=$(curl -s -o /dev/null -w '%{http_code}' -X POST "$GW/api/v1/orders" "${auth[@]}" -H "Idempotency-Key: $key-2" -d "$body")
[ "$code" = 409 ] && pass "second order on the same quote -> 409 QUOTE_ALREADY_CONSUMED" || fail "quote reuse returned $code"

entries=$(curl -fsS "$GW/api/v1/orders/$id/timeline" "${auth[@]}" | json "['entries'].__len__()")
[ "$entries" = 1 ] && pass "timeline has the Created entry" || fail "timeline entries: $entries"

code=$(curl -s -o /dev/null -w '%{http_code}' "$GW/internal/v1/orders/$id")
[ "$code" = 404 ] && pass "internal order API not reachable through the gateway" || fail "internal exposed: $code"

# Read-only look at order-service's own database (dev check only).
sql() {
  # shellcheck disable=SC2016  # $POSTGRES_USER and $1 expand inside the container
  $COMPOSE exec -T postgres sh -c 'psql -U "$POSTGRES_USER" -d orders -tAc "$1"' _ "$1" | tr -d '\r'
}
ev=$(sql "SELECT event_type || ' ' || (payload->>'correlation_id') FROM outbox WHERE aggregate_id = '$id'")
[ "$ev" = "OrderCreated $cid" ] && pass "OrderCreated in the outbox with the request's correlation id" || fail "outbox: $ev"

for _ in 1 2 3 4 5 6 7 8 9 10; do
  pub=$(sql "SELECT published_at IS NOT NULL FROM outbox WHERE aggregate_id = '$id'")
  [ "$pub" = t ] && break
  sleep 0.5
done
[ "$pub" = t ] && pass "relay published it to RabbitMQ" || fail "outbox row not published"

cancel=$(curl -fsS -X POST "$GW/api/v1/orders/$id/cancel" "${auth[@]}" | json "['status']")
[ "$cancel" = Cancelled ] && pass "user cancelled the unpaid order" || fail "cancel: $cancel"
code=$(curl -s -o /dev/null -w '%{http_code}' -X POST "$GW/api/v1/orders/$id/cancel" "${auth[@]}")
[ "$code" = 409 ] && pass "cancel again -> 409 INVALID_TRANSITION" || fail "second cancel returned $code"

curl -fsS "$ORDERS/metrics" | grep -q '^orders_total{status="Cancelled"}' && pass "orders_total metric exported"
echo "order-service smoke: OK"
