#!/usr/bin/env bash
# Sample AFN→IRR exchange rate and a global pricing rule, recorded through
# pricing-service's internal API with a short-lived service token.
# Safe to re-run: nothing is added while a seeded rate/rule is still current.
# The rate is a SAMPLE for dev/demo only — real rates are entered by finance
# in the admin panel (M1.9) with their real source.
set -euo pipefail
cd "$(dirname "$0")/../.."
COMPOSE="docker compose --env-file .env -f infrastructure/docker/docker-compose.yml"
PRICING=${PRICING_URL:-http://localhost:8103}
token=$($COMPOSE exec -T identity-service /server service-token -sub seed -scope pricing:write,pricing:read -ttl 10m)
auth=(-H "Authorization: Bearer $token" -H 'content-type: application/json')
read -r now until <<<"$(python3 -c 'import datetime as d; n=d.datetime.now(d.timezone.utc).replace(microsecond=0); print(n.isoformat().replace("+00:00","Z"), (n+d.timedelta(days=30)).isoformat().replace("+00:00","Z"))')"

if curl -fsS "$PRICING/api/v1/pricing/rates" | grep -q '"source":"manual:sample"'; then
  echo "  rate AFN→IRR: sample already current"
else
  curl -fsS -X POST "$PRICING/internal/v1/pricing/rates" "${auth[@]}" \
    -d "{\"base\":\"AFN\",\"quote\":\"IRR\",\"rate\":\"14000\",\"source\":\"manual:sample\",\"valid_from\":\"$now\",\"valid_until\":\"$until\"}" >/dev/null
  echo "  rate AFN→IRR: 1 AFN = 14,000 IRR (sample, valid 30 days)"
fi

if curl -fsS "$PRICING/internal/v1/pricing/rules" "${auth[@]}" | grep -q '"scope":"global"'; then
  echo "  global pricing rule: already present"
else
  curl -fsS -X POST "$PRICING/internal/v1/pricing/rules" "${auth[@]}" \
    -d "{\"scope\":\"global\",\"scope_ref\":null,\"margin_bps\":500,\"fixed_fee\":{\"amount\":50000,\"currency\":\"IRR\"},\"priority\":100,\"active\":true,\"valid_from\":\"$now\",\"valid_until\":null}" >/dev/null
  echo "  global pricing rule: 5% margin + 5,000 toman fee"
fi
