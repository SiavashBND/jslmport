#!/usr/bin/env bash
# Phase 0 acceptance check:
#   1. hello-service answers through the gateway (HTTP and TLS)
#   2. X-Request-ID is generated/propagated and /internal is not exposed
#   3. the request's trace reaches Tempo (what Grafana's Tempo datasource reads)
#   4. the service's logs reach Loki carrying the same trace_id
set -euo pipefail
GW=${GW:-http://localhost:8080}
TEMPO=${TEMPO:-http://localhost:3200}
LOKI=${LOKI:-http://localhost:3100}
GRAFANA=${GRAFANA:-http://localhost:3000}

pass() { printf '  \033[32m✔\033[0m %s\n' "$1"; }
fail() { printf '  \033[31m✘\033[0m %s\n' "$1"; exit 1; }

echo "Phase 0 smoke test"

trace_id=$(openssl rand -hex 16)
span_id=$(openssl rand -hex 8)
rid="smoke-$(date +%s)"

resp=$(curl -fsS -i -H "X-Request-ID: $rid" \
  -H "traceparent: 00-${trace_id}-${span_id}-01" "$GW/api/v1/hello?name=platform") \
  || fail "gateway did not answer"
[[ "$resp" == *'Hello, platform!'* ]] && pass "gateway -> hello-service: $(tail -n1 <<<"$resp")" || fail "unexpected response: $resp"
grep -qi "^x-request-id: $rid" <<<"$resp" && pass "X-Request-ID propagated ($rid)" || fail "X-Request-ID not echoed"

curl -fsSk "https://localhost:8443/api/v1/hello" >/dev/null && pass "TLS on :8443" || fail "TLS endpoint failed"

code=$(curl -s -o /dev/null -w '%{http_code}' "$GW/internal/v1/anything")
[ "$code" = 404 ] && pass "/internal/* not exposed by gateway" || fail "/internal returned $code"

# Broker: authenticated access and the platform.events exchange.
MQ_USER=$(grep -E '^RABBITMQ_USER=' "$(dirname "$0")/../.env" | cut -d= -f2-)
MQ_PASS=$(grep -E '^RABBITMQ_PASSWORD=' "$(dirname "$0")/../.env" | cut -d= -f2-)
curl -fsS -u "$MQ_USER:$MQ_PASS" "http://localhost:15672/api/exchanges/%2F/platform.events" | grep -q '"type":"topic"' \
  && pass "RabbitMQ: service credentials work, platform.events exchange exists" || fail "RabbitMQ auth or exchange missing"

echo "  … waiting for trace $trace_id in Tempo"
for i in $(seq 1 30); do
  if out=$(curl -fsS "$TEMPO/api/traces/$trace_id" 2>/dev/null) && [[ "$out" == *hello-service* ]]; then
    spans=$(grep -o '"name":"[^"]*"' <<<"$out" | sort -u | tr '\n' ' ')
    pass "trace found in Tempo — spans: $spans"
    break
  fi
  sleep 2
  [ "$i" = 30 ] && fail "trace not found in Tempo"
done

# Same trace, read through Grafana's provisioned Tempo datasource.
GF_USER=${GRAFANA_ADMIN_USER:-admin}
GF_PASS=${GRAFANA_ADMIN_PASSWORD:-$(grep -E '^GRAFANA_ADMIN_PASSWORD=' "$(dirname "$0")/../.env" 2>/dev/null | cut -d= -f2-)}
if out=$(curl -fsS -u "$GF_USER:$GF_PASS" "$GRAFANA/api/datasources/proxy/uid/tempo/api/traces/$trace_id" 2>/dev/null) \
   && [[ "$out" == *hello-service* ]]; then
  pass "trace visible in Grafana (Explore → Tempo → TraceQL: $trace_id)"
else
  fail "Grafana could not read the trace through its Tempo datasource"
fi

echo "  … waiting for logs with trace_id in Loki"
q=$(printf '{project="platform",container="hello-service"} |= "%s"' "$trace_id")
for i in $(seq 1 30); do
  out=$(curl -fsS -G "$LOKI/loki/api/v1/query_range" --data-urlencode "query=$q" --data-urlencode "limit=5" 2>/dev/null || true)
  if [[ "$out" == *"$trace_id"* ]]; then pass "logs found in Loki with the same trace_id"; break; fi
  sleep 2
  [ "$i" = 30 ] && fail "logs not found in Loki"
done

echo "Phase 0 acceptance: OK"
