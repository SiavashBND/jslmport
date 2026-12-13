#!/usr/bin/env bash
# M1.1 smoke test through the gateway:
#   OTP request -> (mock SMS inbox) -> verify -> /users/me -> profile ->
#   refresh rotation + reuse detection -> logout
#   + UserRegistered published to RabbitMQ through the outbox.
set -euo pipefail
cd "$(dirname "$0")/.."
COMPOSE="docker compose --env-file .env -f infrastructure/docker/docker-compose.yml"
GW=${GW:-http://localhost:8080}
IDENTITY=${IDENTITY:-http://localhost:8101}   # dev-only mock SMS inbox (internal API)
MQ=${MQ:-http://localhost:15672}
set -a; source .env; set +a
MQ_AUTH="$RABBITMQ_USER:$RABBITMQ_PASSWORD"

pass() { printf '  \033[32m✔\033[0m %s\n' "$1"; }
fail() { printf '  \033[31m✘\033[0m %s\n' "$1"; exit 1; }
json() { python3 -c "import json,sys; d=json.load(sys.stdin); print(eval('d'+sys.argv[1]))" "$1"; }

echo "identity-service smoke test"

# A random, valid Iranian mobile number so the test can run repeatedly.
phone="+98912$(printf '%07d' $((RANDOM * 32768 + RANDOM)) | cut -c1-7)"

# Every smoke run comes from the same client IP, so the per-IP OTP limit
# (5/hour, by spec) would trip on repeated runs. Reset only that counter in dev Redis.
# The gateway also limits /auth/otp/* to 5 req/min per IP: wait ~1 min between runs.
docker compose --env-file .env -f infrastructure/docker/docker-compose.yml exec -T redis \
  sh -c 'redis-cli --no-auth-warning -a "$REDIS_PASSWORD" --scan --pattern "rl:*:ip:*" | xargs -r redis-cli --no-auth-warning -a "$REDIS_PASSWORD" del' >/dev/null 2>&1 || true

# Temporary queue bound to identity.user_registered to observe the event.
q="smoke.identity.$$"
curl -fsS -u "$MQ_AUTH" -X PUT -H 'content-type: application/json' \
  -d '{"durable":false,"auto_delete":false,"arguments":{"x-expires":120000}}' "$MQ/api/queues/%2F/$q" >/dev/null
curl -fsS -u "$MQ_AUTH" -X POST -H 'content-type: application/json' \
  -d '{"routing_key":"identity.user_registered"}' "$MQ/api/bindings/%2F/e/platform.events/q/$q" >/dev/null

code=$(curl -s -o /dev/null -w '%{http_code}' -X POST "$GW/api/v1/auth/otp/request" \
  -H 'content-type: application/json' -d "{\"phone\":\"$phone\"}")
[ "$code" = 202 ] && pass "OTP requested for ${phone:0:6}***${phone: -4}" || fail "otp request returned $code"

code=$(curl -s -o /dev/null -w '%{http_code}' -X POST "$GW/api/v1/auth/otp/request" \
  -H 'content-type: application/json' -d "{\"phone\":\"$phone\"}")
[ "$code" = 429 ] && pass "immediate resend rate limited (429)" || fail "resend returned $code"

otp=$(curl -fsS -G "$IDENTITY/internal/v1/dev/sms/last" --data-urlencode "phone=$phone" | json "['text']" | grep -oE '[0-9]{6}' | head -1)
[ -n "$otp" ] && pass "code read from the mock SMS inbox" || fail "no code"

login=$(curl -fsS -X POST "$GW/api/v1/auth/otp/verify" -H 'content-type: application/json' \
  -d "{\"phone\":\"$phone\",\"code\":\"$otp\",\"device\":{\"device_id\":\"smoke-$RANDOM$RANDOM\",\"platform\":\"web\"}}")
[ "$(json "['is_new_user']" <<<"$login")" = True ] && pass "verified; new user registered" || fail "verify: $login"
access=$(json "['access_token']" <<<"$login")
refresh=$(json "['refresh_token']" <<<"$login")

me=$(curl -fsS "$GW/api/v1/users/me" -H "Authorization: Bearer $access")
[ "$(json "['phone']" <<<"$me")" = "$phone" ] && pass "GET /users/me with the access token" || fail "me: $me"

curl -fsS -X PUT "$GW/api/v1/profiles/me" -H "Authorization: Bearer $access" -H 'content-type: application/json' \
  -d '{"full_name":"تست","language":"fa"}' >/dev/null && pass "profile updated"

new=$(curl -fsS -X POST "$GW/api/v1/auth/refresh" -H 'content-type: application/json' -d "{\"refresh_token\":\"$refresh\"}")
access2=$(json "['access_token']" <<<"$new")
pass "refresh token rotated"
code=$(curl -s -o /dev/null -w '%{http_code}' -X POST "$GW/api/v1/auth/refresh" -H 'content-type: application/json' -d "{\"refresh_token\":\"$refresh\"}")
[ "$code" = 401 ] && pass "old refresh token rejected (reuse detection)" || fail "reuse returned $code"
code=$(curl -s -o /dev/null -w '%{http_code}' "$GW/api/v1/users/me" -H "Authorization: Bearer $access2")
[ "$code" = 401 ] && pass "session revoked after reuse" || fail "revoked session returned $code"

kid=$(curl -fsS "$GW/.well-known/jwks.json" | json "['keys'][0]['kid']")
[ -n "$kid" ] && pass "JWKS published through the gateway (kid ${kid:0:8}…)"

code=$(curl -s -o /dev/null -w '%{http_code}' -G "$GW/internal/v1/dev/sms/last" --data-urlencode "phone=$phone")
[ "$code" = 404 ] && pass "dev SMS inbox not reachable through the gateway" || fail "inbox exposed: $code"

# Negative test: ten wrong codes lock the phone and the device for 30 minutes;
# even the right code is refused during the lock.
redis() { $COMPOSE exec -T redis sh -c "redis-cli --no-auth-warning -a \"\$REDIS_PASSWORD\" $1" >/dev/null 2>&1; }
phone2="+98912$(printf '%07d' $((RANDOM * 32768 + RANDOM)) | cut -c1-7)"
dev2="smoke-lock-$RANDOM$RANDOM"
wrong() {
  for _ in 1 2 3 4 5; do
    curl -s -o /dev/null -X POST "$IDENTITY/api/v1/auth/otp/verify" -H 'content-type: application/json' \
      -d "{\"phone\":\"$phone2\",\"code\":\"000000\",\"device\":{\"device_id\":\"$dev2\",\"platform\":\"web\"}}"
  done
}
for round in 1 2; do
  redis "del rl:otp-1m:phone:$phone2 rl:otp-dev-1m:device:$dev2"
  redis "--scan --pattern 'rl:otp-1m:ip:*' | xargs -r redis-cli --no-auth-warning -a \"\$REDIS_PASSWORD\" del"
  curl -fsS -X POST "$IDENTITY/api/v1/auth/otp/request" -H 'content-type: application/json' \
    -d "{\"phone\":\"$phone2\",\"device_id\":\"$dev2\"}" >/dev/null || fail "otp request round $round"
  [ "$round" = 2 ] && otp2=$(curl -fsS -G "$IDENTITY/internal/v1/dev/sms/last" --data-urlencode "phone=$phone2" | json "['text']" | grep -oE '[0-9]{6}' | head -1)
  wrong
done
body=$(curl -s -w ' %{http_code}' -X POST "$IDENTITY/api/v1/auth/otp/verify" -H 'content-type: application/json' \
  -d "{\"phone\":\"$phone2\",\"code\":\"$otp2\",\"device\":{\"device_id\":\"$dev2\",\"platform\":\"web\"}}")
[[ "$body" == *LOGIN_TEMPORARILY_LOCKED*429 ]] && pass "10 wrong codes: phone and device locked; correct code refused (429)" || fail "lockout: $body"
redis "del lock:phone:$phone2 lock:device:$dev2"

for _ in $(seq 1 20); do
  msgs=$(curl -fsS -u "$MQ_AUTH" -X POST -H 'content-type: application/json' \
    -d '{"count":5,"ackmode":"ack_requeue_false","encoding":"auto"}' "$MQ/api/queues/%2F/$q/get")
  if [[ "$msgs" == *UserRegistered* && "$msgs" == *"$phone"* ]]; then
    pass "UserRegistered published on platform.events (outbox relay)"; break
  fi
  sleep 1
done
[[ "${msgs:-}" == *UserRegistered* ]] || fail "UserRegistered not received"
curl -fsS -u "$MQ_AUTH" -X DELETE "$MQ/api/queues/%2F/$q" >/dev/null

echo "identity-service smoke: OK"
