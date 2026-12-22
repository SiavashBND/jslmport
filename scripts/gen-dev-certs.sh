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

# Service accounts (client credentials for service-to-service calls).
# Each client gets a random secret file (mounted only into that service);
# identity-service receives a registry holding only SHA-256 hashes.
# Add a line here when a new service needs to call another one.
clients=(
  "order-service pricing:consume,pricing:read,payments:write,payments:read,providers:write,providers:read"
  "provider-engine catalog:read"
  "notification-service orders:read,users:contact"
  "admin-service admin"
)
mkdir -p "$secrets"
registry="{\"clients\":["
sep=""
for entry in "${clients[@]}"; do
  id=${entry%% *}
  scopes=${entry#* }
  f="$secrets/svc-$id.secret"
  if [ ! -f "$f" ]; then
    openssl rand -hex 32 | tr -d '\n' > "$f"
    chmod 644 "$f"   # read by the distroless nonroot user (dev only)
    echo "generated dev service-account secret for $id"
  fi
  hash=$(tr -d '\n' < "$f" | openssl dgst -sha256 -r | cut -d' ' -f1)
  IFS=, read -r -a scope_list <<< "$scopes"
  scopes_json=$(printf '"%s",' "${scope_list[@]}")
  registry+="$sep{\"id\":\"$id\",\"secret_sha256\":\"$hash\",\"scopes\":[${scopes_json%,}]}"
  sep=","
done
registry+="]}"
printf '%s\n' "$registry" > "$secrets/service-clients.json"
chmod 644 "$secrets/service-clients.json"

# Admin panel (Django): its own secrets, mounted only into admin-service.
for name in admin-django-secret admin-field-key; do
  f="$secrets/$name"
  if [ ! -f "$f" ]; then
    openssl rand -hex 32 | tr -d '\n' > "$f"
    chmod 644 "$f"
    echo "generated dev $name"
  fi
done
f="$secrets/admin-bootstrap-password"
if [ ! -f "$f" ]; then
  printf 'Dev-%s' "$(openssl rand -hex 12)" > "$f"
  chmod 644 "$f"
  echo "generated dev first-superadmin password in $f"
fi
