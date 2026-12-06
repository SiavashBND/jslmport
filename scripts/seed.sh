#!/usr/bin/env bash
# Seed data is loaded through each service's internal API (never by writing
# into another service's database). Seeds are added per service in Phase 1:
#   M1.2 catalog operators/bundles, M1.3 FX rates & pricing rules, M1.9 default admin.
set -euo pipefail
cd "$(dirname "$0")"
shopt -s nullglob
seeds=(seed.d/*.sh)
if [ ${#seeds[@]} -eq 0 ]; then
  echo "no seed scripts yet (they arrive with the Phase 1 services)"
  exit 0
fi
for s in "${seeds[@]}"; do echo "== $s"; bash "$s"; done
