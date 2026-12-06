#!/usr/bin/env bash
# Self-signed certificate for the dev gateway (TLS on :8443). Not for prod.
set -euo pipefail
dir="$(cd "$(dirname "$0")/.." && pwd)/infrastructure/gateway/certs"
[ -f "$dir/dev.crt" ] && exit 0
mkdir -p "$dir"
openssl req -x509 -nodes -newkey rsa:2048 -days 365 \
  -subj "/CN=localhost" -addext "subjectAltName=DNS:localhost,IP:127.0.0.1" \
  -keyout "$dir/dev.key" -out "$dir/dev.crt" >/dev/null 2>&1
chmod 644 "$dir/dev.key"   # read by the nginx worker inside the container (dev only)
echo "generated dev certificate in $dir"
