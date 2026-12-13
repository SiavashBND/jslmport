#!/usr/bin/env bash
# M1.5 smoke test against the running stack: a logged-in user pays an order
# through the gateway on the simulated bank, the browser comes back through
# the callback, payment-service verifies the payment server to server and
# publishes PaymentSucceeded with the order's correlation id. A forged
# callback is refused. Run after `make seed`.
set -euo pipefail
cd "$(dirname "$0")/.."
GW=${GW:-http://localhost:8080}
IDENTITY=${IDENTITY:-http://localhost:8101}
PAYMENTS=${PAYMENTS:-http://localhost:8105}
COMPOSE="docker compose --env-file .env -f infrastructure/docker/docker-compose.yml"

pass() { printf '  \033[32m✔\033[0m %s\n' "$1"; }
fail() { printf '  \033[31m✘\033[0m %s\n' "$1"; exit 1; }
json() { python3 -c "import json,sys; d=json.load(sys.stdin); print(eval('d'+sys.argv[1]))" "$1"; }
qs() { python3 -c "import sys,urllib.parse as u; print(u.parse_qs(u.urlparse(sys.argv[1]).query).get(sys.argv[2],[''])[0])" "$1" "$2"; }
location() { curl -s -o /dev/null -w '%{redirect_url}' "$@"; }

echo "payment-service smoke test"

# shellcheck disable=SC2016  # expanded inside the redis container
$COMPOSE exec -T redis sh -c 'redis-cli --no-auth-warning -a "$REDIS_PASSWORD" --scan --pattern "rl:*:ip:*" | xargs -r redis-cli --no-auth-warning -a "$REDIS_PASSWORD" del' >/dev/null 2>&1 || true
phone="+98912$(printf '%07d' $((RANDOM * 32768 + RANDOM)) | cut -c1-7)"
curl -fsS -X POST "$IDENTITY/api/v1/auth/otp/request" -H 'content-type: application/json' -d "{\"phone\":\"$phone\"}" >/dev/null
otp=$(curl -fsS -G "$IDENTITY/internal/v1/dev/sms/last" --data-urlencode "phone=$phone" | json "['text']" | grep -oE '[0-9]{6}' | head -1)
access=$(curl -fsS -X POST "$IDENTITY/api/v1/auth/otp/verify" -H 'content-type: application/json' \
  -d "{\"phone\":\"$phone\",\"code\":\"$otp\",\"device\":{\"device_id\":\"smoke-$RANDOM$RANDOM\",\"platform\":\"web\"}}" | json "['access_token']")
auth=(-H "Authorization: Bearer $access" -H 'content-type: application/json')

recipient="+93799$(printf '%06d' $((RANDOM * 32768 + RANDOM)) | cut -c1-6)"
op=$(curl -fsS -G "$GW/api/v1/catalog/operators/detect" --data-urlencode "msisdn=$recipient" | json "['code']")
product=$(curl -fsS "$GW/api/v1/catalog/products?operator=$op&type=airtime&limit=100" | json "['items'][0]['id']")
quote=$(curl -fsS -X POST "$GW/api/v1/pricing/quote" "${auth[@]}" -d "{\"product_id\":\"$product\",\"pay_currency\":\"IRR\"}" | json "['id']")
cid="smoke-pay-$RANDOM"
order=$(curl -fsS -X POST "$GW/api/v1/orders" "${auth[@]}" -H "Idempotency-Key: smoke-$(date +%s)-$RANDOM" -H "X-Correlation-ID: $cid" \
  -d "{\"quote_id\":\"$quote\",\"recipient_msisdn\":\"$recipient\"}")
id=$(json "['id']" <<<"$order")
toman=$(python3 -c "import sys; print(f'{int(sys.argv[1]) // 10:,}')" "$(json "['pay_amount']['amount']" <<<"$order")")
pass "order $(json "['order_no']" <<<"$order") created: $toman toman"

pay=$(curl -fsS -X POST "$GW/api/v1/orders/$id/pay" "${auth[@]}" -H "Idempotency-Key: pay-$id")
pid=$(json "['payment_id']" <<<"$pay")
redirect=$(json "['redirect_url']" <<<"$pay")
[[ "$redirect" == "$GW/api/v1/payments/mock-gateway/MOCK"* ]] && pass "pay -> redirect to the bank page" || fail "redirect_url: $redirect"
[ "$(curl -fsS "$GW/api/v1/orders/$id" "${auth[@]}" | json "['status']")" = AwaitingPayment ] && pass "order is AwaitingPayment, linked to the payment" || fail "order not AwaitingPayment"
again=$(curl -fsS -X POST "$GW/api/v1/orders/$id/pay" "${auth[@]}" -H "Idempotency-Key: pay-again-$id" | json "['payment_id']")
[ "$again" = "$pid" ] && pass "paying again returns the same payment" || fail "second pay: $again"

page=$(curl -fsS "$redirect")
grep -q "$toman تومان" <<<"$page" && pass "bank page shows $toman toman" || fail "bank page amount"

callback=$(location -X POST "$redirect" --data-urlencode action=pay)
[ "$(qs "$callback" Status)" = OK ] && pass "user paid on the bank page; browser sent to the callback" || fail "callback: $callback"

forged="${callback/Status=OK/Status=NOK}"
code=$(curl -s -o /dev/null -w '%{http_code}' "$forged")
[ "$code" = 403 ] && pass "tampered callback -> 403 (signature)" || fail "forged callback returned $code"

back=$(location "$callback")
[ "$(qs "$back" payment_status)" = succeeded ] && [ "$(qs "$back" order_id)" = "$id" ] \
  && pass "verified server to server; back to the app (payment_status=succeeded)" || fail "back: $back"
back2=$(location "$callback")
[ "$(qs "$back2" payment_status)" = succeeded ] && pass "repeated callback is harmless" || fail "repeated: $back2"

code=$(curl -s -o /dev/null -w '%{http_code}' "$GW/internal/v1/payments/$pid")
[ "$code" = 404 ] && pass "internal payment API not reachable through the gateway" || fail "internal exposed: $code"

sql() {
  # shellcheck disable=SC2016  # $POSTGRES_USER and $1 expand inside the container
  $COMPOSE exec -T postgres sh -c 'psql -U "$POSTGRES_USER" -d payment -tAc "$1"' _ "$1" | tr -d '\r'
}
row=$(sql "SELECT status || ' ' || coalesce(gateway_reference, '-') FROM payment_intents WHERE id = '$pid'")
[[ "$row" == "succeeded "* ]] && pass "payment succeeded, bank reference ${row#* }" || fail "payment row: $row"
ev=$(sql "SELECT count(*) || ' ' || max(payload->>'correlation_id') FROM outbox WHERE aggregate_id = '$pid' AND event_type = 'PaymentSucceeded'")
[ "$ev" = "1 $cid" ] && pass "one PaymentSucceeded in the outbox, with the order's correlation id" || fail "outbox: $ev"
for _ in 1 2 3 4 5 6 7 8 9 10; do
  pub=$(sql "SELECT published_at IS NOT NULL FROM outbox WHERE aggregate_id = '$pid'")
  [ "$pub" = t ] && break
  sleep 0.5
done
[ "$pub" = t ] && pass "relay published it to RabbitMQ" || fail "outbox row not published"
cb=$(sql "SELECT count(*) FILTER (WHERE signature_valid) || '/' || count(*) FROM gateway_callbacks WHERE intent_id = '$pid'")
[ "$cb" = 2/3 ] && pass "all 3 callbacks stored raw (2 valid, 1 forged)" || fail "callbacks: $cb"

curl -fsS "$PAYMENTS/metrics" | grep -q '^payments_total{gateway="mock",result="succeeded"}' && pass "payments_total metric exported" || fail "metric"
echo "payment-service smoke: OK"
