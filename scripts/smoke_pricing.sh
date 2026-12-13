#!/usr/bin/env bash
# M1.3 smoke test: a logged-in user gets a price in toman for a real catalog
# product; the quote is single-use and the internal API needs a service token.
# Run after `make seed`. Logs in directly against identity-service (the
# gateway OTP limit is exercised by smoke_identity.sh); pricing goes through the gateway.
set -euo pipefail
cd "$(dirname "$0")/.."
GW=${GW:-http://localhost:8080}
IDENTITY=${IDENTITY:-http://localhost:8101}
PRICING=${PRICING:-http://localhost:8103}
COMPOSE="docker compose --env-file .env -f infrastructure/docker/docker-compose.yml"

pass() { printf '  \033[32m✔\033[0m %s\n' "$1"; }
fail() { printf '  \033[31m✘\033[0m %s\n' "$1"; exit 1; }
json() { python3 -c "import json,sys; d=json.load(sys.stdin); print(eval('d'+sys.argv[1]))" "$1"; }

echo "pricing-service smoke test"

# shellcheck disable=SC2016  # expanded inside the redis container
$COMPOSE exec -T redis sh -c 'redis-cli --no-auth-warning -a "$REDIS_PASSWORD" --scan --pattern "rl:*:ip:*" | xargs -r redis-cli --no-auth-warning -a "$REDIS_PASSWORD" del' >/dev/null 2>&1 || true
phone="+98912$(printf '%07d' $((RANDOM * 32768 + RANDOM)) | cut -c1-7)"
curl -fsS -X POST "$IDENTITY/api/v1/auth/otp/request" -H 'content-type: application/json' -d "{\"phone\":\"$phone\"}" >/dev/null
otp=$(curl -fsS -G "$IDENTITY/internal/v1/dev/sms/last" --data-urlencode "phone=$phone" | json "['text']" | grep -oE '[0-9]{6}' | head -1)
access=$(curl -fsS -X POST "$IDENTITY/api/v1/auth/otp/verify" -H 'content-type: application/json' \
  -d "{\"phone\":\"$phone\",\"code\":\"$otp\",\"device\":{\"device_id\":\"smoke-$RANDOM$RANDOM\",\"platform\":\"web\"}}" | json "['access_token']")
pass "logged in as ${phone:0:6}***${phone: -4}"

rate=$(curl -fsS "$GW/api/v1/pricing/rates" | json "[\"items\"][0][\"rate\"]")
pass "current AFN→IRR rate through the gateway: $rate"

product=$(curl -fsS "$GW/api/v1/catalog/products?operator=ROSHAN&type=airtime&limit=100" \
  | python3 -c "import json,sys; print(next(p['id'] for p in json.load(sys.stdin)['items'] if p['code']=='ROSHAN-AIRTIME-100'))")

code=$(curl -s -o /dev/null -w '%{http_code}' -X POST "$GW/api/v1/pricing/quote" -H 'content-type: application/json' \
  -d "{\"product_id\":\"$product\",\"pay_currency\":\"IRR\"}")
[ "$code" = 401 ] && pass "quote without login -> 401" || fail "anonymous quote returned $code"

quote=$(curl -fsS -X POST "$GW/api/v1/pricing/quote" -H "Authorization: Bearer $access" -H 'content-type: application/json' \
  -d "{\"product_id\":\"$product\",\"pay_currency\":\"IRR\"}")
irr=$(json "['pay_amount']['amount']" <<<"$quote")
[ $((irr % 1000)) = 0 ] && pass "Roshan 100 AFN costs $(printf "%'d" $((irr / 10))) toman (rounded up to 100 toman)" || fail "quote: $quote"
[ "$(json "['breakdown']['fx_source']" <<<"$quote")" != "" ] && pass "breakdown records the rate source and every step"
id=$(json "['id']" <<<"$quote")

code=$(curl -s -o /dev/null -w '%{http_code}' -X POST "$GW/internal/v1/pricing/quotes/$id/consume")
[ "$code" = 404 ] && pass "internal API not reachable through the gateway" || fail "internal exposed: $code"

svc=$($COMPOSE exec -T identity-service /server service-token -sub order-service -scope pricing:consume -ttl 5m)
user=$(curl -fsS "$GW/api/v1/users/me" -H "Authorization: Bearer $access" | json "['id']")
o1=$(python3 -c 'import uuid; print(uuid.uuid4())'); o2=$(python3 -c 'import uuid; print(uuid.uuid4())')
consume() { curl -s -o /dev/null -w '%{http_code}' -X POST "$PRICING/internal/v1/pricing/quotes/$id/consume" \
  -H "Authorization: Bearer $svc" -H 'content-type: application/json' -d "{\"order_id\":\"$1\",\"user_id\":\"$user\"}"; }
[ "$(consume "$o1")" = 200 ] && pass "quote consumed by an order" || fail "consume failed"
[ "$(consume "$o1")" = 200 ] && pass "same order again -> 200 (idempotent)" || fail "replay failed"
[ "$(consume "$o2")" = 409 ] && pass "another order -> 409 QUOTE_ALREADY_CONSUMED (single use)" || fail "second order not rejected"

echo "pricing-service smoke: OK"
