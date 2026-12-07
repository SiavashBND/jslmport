#!/usr/bin/env bash
# M1.2 smoke test: operator detection and product listing through the
# gateway, internal API protected by service tokens. Run after `make seed`.
set -euo pipefail
cd "$(dirname "$0")/.."
GW=${GW:-http://localhost:8080}
CATALOG=${CATALOG:-http://localhost:8102}

pass() { printf '  \033[32m✔\033[0m %s\n' "$1"; }
fail() { printf '  \033[31m✘\033[0m %s\n' "$1"; exit 1; }
json() { python3 -c "import json,sys; d=json.load(sys.stdin); print(eval('d'+sys.argv[1]))" "$1"; }

echo "catalog-service smoke test"

op=$(curl -fsS -G "$GW/api/v1/catalog/operators/detect" --data-urlencode "msisdn=0791234567" | json "['code']")
[ "$op" = ROSHAN ] && pass "0791234567 detected as Roshan" || fail "detect returned $op"

code=$(curl -s -o /dev/null -w '%{http_code}' -G "$GW/api/v1/catalog/operators/detect" --data-urlencode "msisdn=+93751234567")
[ "$code" = 422 ] && pass "unknown prefix -> 422 OPERATOR_NOT_DETECTED" || fail "unknown prefix returned $code"

n=$(curl -fsS "$GW/api/v1/catalog/operators?country=AF" | json "['items'].__len__()")
[ "$n" -ge 5 ] && pass "$n Afghan operators listed" || fail "operators: $n"

page=$(curl -fsS "$GW/api/v1/catalog/products?operator=ROSHAN&limit=3")
n=$(json "['items'].__len__()" <<<"$page"); next=$(json "['next_cursor']" <<<"$page")
[ "$n" = 3 ] && [ "$next" != None ] && pass "published products paginated (3 per page, next cursor)" \
  || fail "products: n=$n next=$next (run make seed first)"

code=$(curl -s -o /dev/null -w '%{http_code}' -X POST "$GW/internal/v1/catalog/products")
[ "$code" = 404 ] && pass "internal API not reachable through the gateway" || fail "internal exposed: $code"
code=$(curl -s -o /dev/null -w '%{http_code}' -X POST "$CATALOG/internal/v1/catalog/products" -d '{}')
[ "$code" = 401 ] && pass "internal API rejects calls without a service token" || fail "no-token call returned $code"

echo "catalog-service smoke: OK"
