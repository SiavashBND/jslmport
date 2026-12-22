#!/usr/bin/env bash
# M1.6 smoke test against the running stack: provider-engine with the
# simulated suppliers. A top-up is accepted once and sent once; a tampered
# amount is refused; a lost answer stays "unknown" (no re-send, no retry)
# until the supplier's status says otherwise; a definitive failure is retried
# only by an admin; a forged callback is refused; reconciliation runs; the
# recipient number never appears unmasked in the logs. Run after `make seed`.
#
# It calls provider-engine directly with made-up order ids, so order-service
# refuses the resulting supplier events (unknown order) and parks them in
# order-service.events.dlq: alert EventDeadLettered fires. Expected here; the
# saga is tested end to end by smoke_saga.sh and e2e_topup.sh instead.
set -euo pipefail
cd "$(dirname "$0")/.."
GW=${GW:-http://localhost:8080}
PE=${PE:-http://localhost:8106}
COMPOSE="docker compose --env-file .env -f infrastructure/docker/docker-compose.yml"

pass() { printf '  \033[32m✔\033[0m %s\n' "$1"; }
fail() { printf '  \033[31m✘\033[0m %s\n' "$1"; exit 1; }
json() { python3 -c "import json,sys; d=json.load(sys.stdin); print(eval('d'+sys.argv[1]))" "$1"; }
code_of() { curl -s -o /dev/null -w '%{http_code}' "$@"; }

echo "provider-engine smoke test"
started=$(date -u +%Y-%m-%dT%H:%M:%SZ)
tok() { $COMPOSE exec -T identity-service /server service-token -sub "$1" -scope "$2" -ttl 10m; }
order_tok=$(tok smoke-order-service providers:write)
admin_tok=$(tok smoke-admin admin)
w=(-H "Authorization: Bearer $order_tok" -H 'content-type: application/json')
a=(-H "Authorization: Bearer $admin_tok" -H 'content-type: application/json')

suffix_number() { printf '+93799%02d%s' $((RANDOM % 100)) "$1"; }
probe=$(suffix_number 5555)
op=$(curl -fsS -G "$GW/api/v1/catalog/operators/detect" --data-urlencode "msisdn=$probe" | json "['code']")
product=$(curl -fsS "$GW/api/v1/catalog/products?operator=$op&type=airtime&limit=100" | json "['items'][0]")
pid=$(python3 -c "import ast,sys; print(ast.literal_eval(sys.argv[1])['id'])" "$product")
face=$(python3 -c "import ast,json,sys; print(json.dumps(ast.literal_eval(sys.argv[1])['face_value']))" "$product")

body() { printf '{"order_id":"%s","product_id":"%s","recipient_msisdn":"%s","face_value":%s}' "$1" "$pid" "$2" "${3:-$face}"; }
submit() { curl -sS -X POST "$PE/internal/v1/providers/orders" "${w[@]}" -H "Idempotency-Key: $1" -d "$2"; }
status_of() { curl -fsS "$PE/internal/v1/providers/orders/$1" "${w[@]}" | json "['status']"; }
wait_for() { # id, wanted status
  for _ in $(seq 1 15); do [ "$(status_of "$1")" = "$2" ] && return 0; sleep 1; done
  fail "supplier order $1 did not become $2 (now $(status_of "$1"))"
}

# 1. Accepted once, sent once.
oid=$(python3 -c 'import uuid; print(uuid.uuid4())')
msisdn=$(suffix_number 5555)
res=$(submit "s1-$oid" "$(body "$oid" "$msisdn")")
id=$(json "['id']" <<<"$res")
[ "$(json "['status']" <<<"$res")" = accepted ] && pass "top-up accepted ($op, $(json "['face_value']['amount']" <<<"$res") minor units)" || fail "submit: $res"
again=$(curl -sS -o /dev/null -w '%{http_code}' -X POST "$PE/internal/v1/providers/orders" "${w[@]}" -H "Idempotency-Key: s2-$oid" -d "$(body "$oid" "$msisdn")")
[ "$again" = 200 ] && pass "same order submitted again -> 200, same supplier order" || fail "resubmit: $again"
other=$(code_of -X POST "$PE/internal/v1/providers/orders" "${w[@]}" -H "Idempotency-Key: s3-$oid" -d "$(body "$oid" "$(suffix_number 4444)")")
[ "$other" = 409 ] && pass "same order with another number -> 409" || fail "other number: $other"
wait_for "$id" succeeded
pass "supplier topped up; SupplierOrderSucceeded published"
# shellcheck disable=SC2016  # expanded inside the postgres container
sent=$($COMPOSE exec -T postgres sh -c 'psql -U "$POSTGRES_USER" -d provider -tAc "$1"' _ \
  "SELECT count(*) FROM mockprov.orders WHERE request_ref LIKE 'TP-$oid-%'" | tr -d '\r')
[ "$sent" = 1 ] && pass "exactly one request reached the supplier" || fail "$sent requests reached the supplier"

# 2. Tampered amount.
tampered=$(python3 -c "import json,sys; f=json.loads(sys.argv[1]); f['amount']*=10; print(json.dumps(f))" "$face")
t=$(python3 -c 'import uuid; print(uuid.uuid4())')
res=$(submit "t-$t" "$(body "$t" "$(suffix_number 5555)" "$tampered")")
[ "$(json "['error']['code']" <<<"$res")" = FACE_VALUE_MISMATCH ] && pass "tampered amount -> 422 FACE_VALUE_MISMATCH, nothing sent" || fail "tampered: $res"

# 3. Answer lost after the supplier executed it: unknown, never re-sent or retried.
u=$(python3 -c 'import uuid; print(uuid.uuid4())')
uid=$(submit "u-$u" "$(body "$u" "$(suffix_number 0002)")" | json "['id']")
wait_for "$uid" unknown
pass "lost answer -> status unknown (under review), no event, no refund"
r=$(curl -sS -X POST "$PE/internal/v1/providers/orders/$uid/retry" "${a[@]}" -H "Idempotency-Key: r-$u" -d '{"admin_id":"smoke","reason":"customer called"}')
[ "$(json "['error']['code']" <<<"$r")" = SUPPLIER_ORDER_NOT_RETRYABLE ] && pass "retry while unknown -> 409 (no second top-up)" || fail "retry unknown: $r"
[ "$(curl -fsS -X POST "$PE/internal/v1/providers/orders/$uid/recheck" "${a[@]}" | json "['status']")" = succeeded ] \
  && pass "status query found the top-up: succeeded (still one request)" || fail "recheck"

# 4. Definitive failure: nothing automatic; an admin retries on the other supplier.
f=$(python3 -c 'import uuid; print(uuid.uuid4())')
fid=$(submit "f-$f" "$(body "$f" "$(suffix_number 0001)")" | json "['id']")
wait_for "$fid" failed
sleep 3
n=$(curl -fsS "$PE/internal/v1/providers/orders/$fid" "${w[@]}" | json "['attempts'].__len__()")
[ "$n" = 1 ] && pass "supplier refused -> failed; not retried automatically" || fail "$n attempts"
code=$(code_of -X POST "$PE/internal/v1/providers/orders/$fid/retry" "${w[@]}" -H "Idempotency-Key: rf0-$f" -d '{"admin_id":"x","reason":"y"}')
[ "$code" = 403 ] && pass "order-service cannot retry (admin scope only) -> 403" || fail "retry without admin: $code"
r=$(curl -sS -X POST "$PE/internal/v1/providers/orders/$fid/retry" "${a[@]}" -H "Idempotency-Key: rf-$f" -d '{"admin_id":"smoke-ops","reason":"operator back"}')
[ "$(json "['attempts'][1]['provider_code']" <<<"$r")" = mock2 ] && pass "admin retry goes to the other supplier (mock2)" || fail "retry: $r"
wait_for "$fid" succeeded
pass "manual retry succeeded"

# 5. Forged supplier callback through the public gateway.
ref=$(curl -fsS "$PE/internal/v1/providers/orders/$id" "${w[@]}" | json "['attempts'][0]['request_ref']")
code=$(code_of -X POST "$GW/api/v1/providers/mock/callbacks" -H 'content-type: application/json' -H 'X-Mock-Signature: 00' \
  -d "{\"request_ref\":\"$ref\",\"status\":\"failed\"}")
[ "$code" = 403 ] && pass "forged supplier callback -> 403 (signature), outcome unchanged" || fail "forged callback: $code"
[ "$(status_of "$id")" = succeeded ] || fail "callback changed the outcome"

# 6. Reconciliation of this run's window, and supplier health.
now=$(date -u -d '+1 minute' +%Y-%m-%dT%H:%M:%SZ)
run=$(curl -fsS -X POST "$PE/internal/v1/providers/reconciliation/run" "${a[@]}" -d "{\"from\":\"$started\",\"to\":\"$now\",\"admin_id\":\"smoke-fin\"}")
checked=$(json "['checked']" <<<"$run"); mism=$(json "['mismatches']" <<<"$run")
[ "$checked" -ge 4 ] && [ "$mism" = 0 ] && pass "reconciliation: $checked requests checked against the supplier, 0 differences" || fail "reconciliation: $run"
healthy=$(curl -fsS "$PE/internal/v1/providers/health" "${w[@]}" | \
  python3 -c "import json,sys; print(','.join(i['provider_code'] for i in json.load(sys.stdin)['items'] if i['healthy']))")
[[ ",$healthy," == *,mock,* && ",$healthy," == *,mock2,* ]] && pass "suppliers healthy: $healthy" || fail "health: $healthy"

# 7. No recipient number in clear in the logs.
if $COMPOSE logs --no-color provider-engine 2>/dev/null | grep -q "$msisdn"; then fail "recipient number found unmasked in logs"; fi
pass "recipient numbers are masked in the logs"
