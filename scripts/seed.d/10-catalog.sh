#!/usr/bin/env bash
# Sample airtime and data bundles for every Afghan operator, created through
# catalog-service's internal API with a short-lived service token (never by
# writing into catalog's database). Safe to re-run: existing codes are kept.
set -euo pipefail
cd "$(dirname "$0")/../.."
COMPOSE="docker compose --env-file .env -f infrastructure/docker/docker-compose.yml"
token=$($COMPOSE exec -T identity-service /server service-token -sub seed -scope catalog:write -ttl 10m)
CATALOG_URL=${CATALOG_URL:-http://localhost:8102} SERVICE_TOKEN="$token" \
  python3 scripts/seed.d/catalog_products.py
