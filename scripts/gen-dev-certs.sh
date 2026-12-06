#!/usr/bin/env bash
# Dev-only key material (never used in staging/prod, never committed):
#   - self-signed certificate for the gateway (TLS on :8443)
#   - RSA key that identity-service signs access tokens with (Docker secret)
set -euo pipefail
root="$(cd "$(dirname "$0")/.." && pwd)"

certs="$root/infrastructure/gateway/certs"
if [ ! -f "$certs/dev.crt" ]; then
  mkdir -p "$certs"
  openssl req -x509 -nodes -newkey rsa:2048 -days 365 \
    -subj "/CN=localhost" -addext "subjectAltName=DNS:localhost,IP:127.0.0.1" \
    -keyout "$certs/dev.key" -out "$certs/dev.crt" >/dev/null 2>&1
  chmod 644 "$certs/dev.key"   # read by the nginx worker inside the container (dev only)
  echo "generated dev TLS certificate in $certs"
fi

secrets="$root/infrastructure/secrets"
if [ ! -f "$secrets/identity-jwt.pem" ]; then
  mkdir -p "$secrets"
  openssl genpkey -algorithm RSA -pkeyopt rsa_keygen_bits:2048 -out "$secrets/identity-jwt.pem" 2>/dev/null
  chmod 644 "$secrets/identity-jwt.pem"   # read by the distroless nonroot user (dev only)
  echo "generated dev JWT signing key in $secrets"
fi
