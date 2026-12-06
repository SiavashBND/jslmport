#!/usr/bin/env bash
# Verifies CLAUDE.md rule #1: each service's Postgres user can connect to its
# own database and to no other.
set -euo pipefail
cd "$(dirname "$0")/.."
set -a; source .env; set +a
COMPOSE="docker compose --env-file .env -f infrastructure/docker/docker-compose.yml"
SERVICES="identity catalog pricing orders payment provider notification admin"
failures=0
for user_svc in $SERVICES; do
  var="$(echo "$user_svc" | tr '[:lower:]' '[:upper:]')_DB_PASSWORD"
  for db in $SERVICES postgres; do
    if $COMPOSE exec -T -e PGPASSWORD="${!var}" postgres \
         psql -h 127.0.0.1 -U "${user_svc}_svc" -d "$db" -tAc 'select 1' >/dev/null 2>&1; then
      ok=yes; else ok=no; fi
    expected=no; [ "$db" = "$user_svc" ] && expected=yes
    if [ "$ok" != "$expected" ]; then
      echo "  ✘ ${user_svc}_svc -> $db: connect=$ok (expected $expected)"; failures=$((failures+1))
    fi
  done
done
if [ "$failures" -eq 0 ]; then
  echo "  ✔ every service user reaches only its own database ($(wc -w <<<"$SERVICES") services checked)"
else
  exit 1
fi
