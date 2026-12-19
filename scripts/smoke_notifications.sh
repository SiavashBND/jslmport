#!/usr/bin/env bash
# M1.8 smoke test against the running stack: the buyer's SMS, in their
# language, for each outcome of an order. Run after `make seed`.
#
#   1. paid → topped up: "payment received" then "top-up done" (Pashto buyer)
#   2. payment cancelled at the bank: "payment did not go through" (Dari buyer)
#   3. every supplier refuses → refund: "money is being returned" then
#      "money returned" (Persian buyer)
#   4. supplier's answer lost: the "being checked" SMS waits (not sent at once)
#   5. no SMS for another order's number, nothing unmasked in the logs
set -euo pipefail
cd "$(dirname "$0")/.."
GW=${GW:-http://localhost:8080}
IDENTITY=${IDENTITY:-http://localhost:8101}
ORDERS=${ORDERS:-http://localhost:8104}
NOTIF=${NOTIF:-http://localhost:8107}
PE=${PE:-http://localhost:8106}
COMPOSE="docker compose --env-file .env -f infrastructure/docker/docker-compose.yml"

pass() { printf '  \033[32m✔\033[0m %s\n' "$1"; }
fail() { printf '  \033[31m✘\033[0m %s\n' "$1"; exit 1; }
json() { python3 -c "import json,sys; d=json.load(sys.stdin); print(eval('d'+sys.argv[1]))" "$1"; }
location() { curl -s -o /dev/null -w '%{redirect_url}' "$@"; }
uuid() { python3 -c 'import uuid; print(uuid.uuid4())'; }

echo "notification smoke test (SMS in four languages)"
started=$(date -u +%Y-%m-%dT%H:%M:%SZ)
tok() { $COMPOSE exec -T identity-service /server service-token -sub "$1" -scope "$2" -ttl 15m; }
admin_tok=$(tok smoke-admin-panel admin)
a=(-H "Authorization: Bearer $admin_tok" -H 'content-type: application/json')

# login <language> → sets PHONE and TOKEN
login() {
  # shellcheck disable=SC2016  # expanded inside the redis container
  $COMPOSE exec -T redis sh -c 'redis-cli --no-auth-warning -a "$REDIS_PASSWORD" --scan --pattern "rl:*:ip:*" | xargs -r redis-cli --no-auth-warning -a "$REDIS_PASSWORD" del' >/dev/null 2>&1 || true
  local otp
  PHONE="+98912$(printf '%07d' $((RANDOM * 32768 + RANDOM)) | cut -c1-7)"
  curl -fsS -X POST "$IDENTITY/api/v1/auth/otp/request" -H 'content-type: application/json' -d "{\"phone\":\"$PHONE\"}" >/dev/null
  otp=$(curl -fsS -G "$IDENTITY/internal/v1/dev/sms/last" --data-urlencode "phone=$PHONE" | json "['text']" | grep -oE '[0-9]{6}' | head -1)
  TOKEN=$(curl -fsS -X POST "$IDENTITY/api/v1/auth/otp/verify" -H 'content-type: application/json' \
    -d "{\"phone\":\"$PHONE\",\"code\":\"$otp\",\"device\":{\"device_id\":\"notif-$RANDOM$RANDOM\",\"platform\":\"web\"}}" | json "['access_token']")
  curl -fsS -X PUT "$GW/api/v1/profiles/me" -H "Authorization: Bearer $TOKEN" -H 'content-type: application/json' \
    -d "{\"language\":\"$1\",\"notification_prefs\":{\"sms\":true,\"push\":false}}" >/dev/null
}

number() { printf '+93799%02d%s' $((RANDOM % 100)) "$1"; }
new_order() { # token, last four digits
  local msisdn op product quote
  msisdn=$(number "$2")
  op=$(curl -fsS -G "$GW/api/v1/catalog/operators/detect" --data-urlencode "msisdn=$msisdn" | json "['code']")
  product=$(curl -fsS "$GW/api/v1/catalog/products?operator=$op&type=airtime&limit=100" | json "['items'][0]['id']")
  quote=$(curl -fsS -X POST "$GW/api/v1/pricing/quote" -H "Authorization: Bearer $1" -H 'content-type: application/json' \
    -d "{\"product_id\":\"$product\",\"pay_currency\":\"IRR\"}" | json "['id']")
  curl -fsS -X POST "$GW/api/v1/orders" -H "Authorization: Bearer $1" -H 'content-type: application/json' \
    -H "Idempotency-Key: notif-$(uuid)" -d "{\"quote_id\":\"$quote\",\"recipient_msisdn\":\"$msisdn\"}" | json "['id']"
}
pay() {
  local redirect callback
  redirect=$(curl -fsS -X POST "$GW/api/v1/orders/$2/pay" -H "Authorization: Bearer $1" -H "Idempotency-Key: pay-$2" | json "['redirect_url']")
  callback=$(location -X POST "$redirect" --data-urlencode "action=$3")
  location "$callback" >/dev/null
}
order() { curl -fsS "$ORDERS/internal/v1/orders/$1" "${a[@]}"; }
wait_order() {
  local o
  for _ in $(seq 1 60); do
    o=$(order "$1")
    if python3 -c "import json,sys; d=json.loads(sys.argv[1]); sys.exit(0 if ($2) else 1)" "$o"; then return 0; fi
    sleep 1
  done
  fail "$3: $(json "['status']" <<<"$o")"
}
inbox() { curl -fsS -G "$NOTIF/internal/v1/dev/sms" "${a[@]}" --data-urlencode "phone=$1"; }
# wait_sms <phone> <count> → prints the texts, one per line
wait_sms() {
  local box
  for _ in $(seq 1 30); do
    box=$(inbox "$1")
    if [ "$(json "['items'].__len__()" <<<"$box")" -ge "$2" ]; then
      python3 -c "import json,sys; [print(m['text'].replace(chr(10),' ')) for m in json.load(sys.stdin)['items']]" <<<"$box"
      return 0
    fi
    sleep 1
  done
  fail "expected $2 SMS for $1, got: $box"
}
expect() { # texts, line number, fragment, description
  sed -n "$2p" <<<"$1" | grep -qF -- "$3" && pass "$4" || fail "$4: $(sed -n "$2p" <<<"$1")"
}
notes() { curl -fsS "$NOTIF/internal/v1/notifications?order_id=$1" "${a[@]}"; }

# 1. Happy path, Pashto buyer.
login ps; p1=$PHONE; t1=$TOKEN
o1=$(new_order "$t1" 5555)
pay "$t1" "$o1" pay
wait_order "$o1" "d['status'] == 'Completed'" "happy path"
no1=$(order "$o1" | json "['order_no']")
sms=$(wait_sms "$p1" 2)
expect "$sms" 1 "فرمایش $no1:" "1. Pashto: payment SMS names the order"
expect "$sms" 1 "تومان تادیه شول" "   … and the amount in toman"
expect "$sms" 2 "فرمایش $no1 بشپړ شو" "   Pashto: top-up done SMS"
grep -qE '\+93799[0-9]{6}' <<<"$sms" && fail "full recipient number in an SMS" || pass "   recipient number masked in the SMS"
price=$(order "$o1" | json "['pay_amount']['amount']")
toman=$(python3 -c "print(f'{$price // 10:,}')")
expect "$sms" 1 "$toman" "   amount equals the locked price ($toman toman)"

# 2. Payment cancelled at the bank, Dari buyer.
login prs; p2=$PHONE; t2=$TOKEN
o2=$(new_order "$t2" 5555)
pay "$t2" "$o2" cancel
wait_order "$o2" "d['status'] == 'PaymentFailed'" "payment failure"
sms=$(wait_sms "$p2" 1)
expect "$sms" 1 "پرداخت فرمایش $(order "$o2" | json "['order_no']") انجام نشد" "2. Dari: payment failed SMS"

# 3. Every supplier refuses → refund, Persian buyer.
login fa; p3=$PHONE; t3=$TOKEN
o3=$(new_order "$t3" 0008)
pay "$t3" "$o3" pay
wait_order "$o3" "d['status'] in ('SupplierFailed', 'RefundPending', 'Refunded')" "all suppliers refuse"
if [ "$(order "$o3" | json "['status']")" = SupplierFailed ]; then # above the automatic ceiling
  curl -fsS -X POST "$ORDERS/internal/v1/orders/$o3/refund/approve" "${a[@]}" -H "Idempotency-Key: n3-$o3" \
    -d '{"admin_id":"finance-1","reason":"top-up not delivered"}' >/dev/null
fi
wait_order "$o3" "d['status'] == 'Refunded'" "refund"
sms=$(wait_sms "$p3" 3)
no3=$(order "$o3" | json "['order_no']")
expect "$sms" 1 "پرداخت سفارش $no3 به مبلغ" "3. Persian: payment SMS"
expect "$sms" 2 "شارژ سفارش $no3 انجام نشد" "   refund on its way SMS"
expect "$sms" 3 "سفارش $no3 به حساب شما برگشت داده شد" "   refund done SMS"
[ "$(wait_sms "$p3" 3 | wc -l)" = 3 ] && pass "   no 'top-up done' SMS for a refunded order" || fail "extra SMS"

# 4. Supplier's answer lost: the "being checked" SMS waits.
login en; p4=$PHONE; t4=$TOKEN
o4=$(new_order "$t4" 0002)
pay "$t4" "$o4" pay
wait_order "$o4" "d['under_review']" "unknown outcome"
for _ in $(seq 1 20); do
  n=$(notes "$o4" | python3 -c "import json,sys; print([i for i in json.load(sys.stdin)['items'] if i['template']=='order_under_review'])")
  [ "$n" != "[]" ] && break
  sleep 1
done
python3 -c "
import json,sys,datetime as dt
i=[i for i in json.loads(sys.argv[1])['items'] if i['template']=='order_under_review'][0]
wait=(dt.datetime.fromisoformat(i['send_after'].replace('Z','+00:00'))-dt.datetime.fromisoformat(i['created_at'].replace('Z','+00:00'))).total_seconds()
assert i['status']=='pending' and wait>=540, i
" "$(notes "$o4")" && pass "4. lost answer: 'being checked' SMS queued for later, not sent at once" || fail "under-review SMS: $(notes "$o4")"
[ "$(inbox "$p4" | json "['items'].__len__()")" = 1 ] && pass "   only the payment SMS so far" || fail "inbox: $(inbox "$p4")"
# Resolve it (the status check finds the top-up) so the order does not linger.
curl -fsS -X POST "$PE/internal/v1/providers/orders/$(order "$o4" | json "['provider_request_id']")/recheck" "${a[@]}" >/dev/null
wait_order "$o4" "d['status'] == 'Completed'" "after status check"
sms=$(wait_sms "$p4" 2)
expect "$sms" 2 "was sent to" "   resolved → 'top-up done' SMS; the queued 'being checked' SMS will be dropped"

# 5. Nothing unmasked in the logs; the ledger of messages is per order.
if $COMPOSE logs --since "$started" notification-service 2>/dev/null | grep -qE '\+98912[0-9]{7}|\+93799[0-9]{6}'; then
  fail "a full phone number is in notification-service logs"
fi
pass "5. no full phone number in notification-service logs"
[ "$(notes "$o1" | python3 -c "import json,sys; print(sorted((i['template'],i['status'],i['language']) for i in json.load(sys.stdin)['items']))")" \
  = "[('order_completed', 'sent', 'ps'), ('payment_succeeded', 'sent', 'ps')]" ] && pass "   admin view: two SMS sent for order 1, in Pashto" || fail "admin view: $(notes "$o1")"
curl -fsS "$NOTIF/metrics" | grep -q '^notification_sms_parts_total' && pass "   SMS parts counted for billing" || fail "metrics"
echo "notification smoke: OK"
