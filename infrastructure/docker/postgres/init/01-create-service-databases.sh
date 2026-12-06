#!/usr/bin/env bash
# Creates one database and one login role per service. Each role owns only
# its own database; PUBLIC loses CONNECT on every database, so no service can
# connect to another service's database (CLAUDE.md rule #1).
# Runs once, on first start of an empty data volume.
set -euo pipefail

SERVICES="identity catalog pricing orders payment provider notification admin"

for svc in $SERVICES; do
  var="$(echo "$svc" | tr '[:lower:]' '[:upper:]')_DB_PASSWORD"
  pass="${!var:-}"
  if [ -z "$pass" ]; then
    echo "missing $var" >&2
    exit 1
  fi
  role="${svc}_svc"
  echo "creating database ${svc} owned by ${role}"
  psql -v ON_ERROR_STOP=1 --username "$POSTGRES_USER" --dbname postgres \
       -v role="$role" -v pass="$pass" -v db="$svc" <<'SQL'
CREATE ROLE :"role" LOGIN PASSWORD :'pass' NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT CONNECTION LIMIT 50;
CREATE DATABASE :"db" OWNER :"role" ENCODING 'UTF8' TEMPLATE template0;
REVOKE ALL ON DATABASE :"db" FROM PUBLIC;
GRANT CONNECT, TEMPORARY ON DATABASE :"db" TO :"role";
SQL
  psql -v ON_ERROR_STOP=1 --username "$POSTGRES_USER" --dbname "$svc" -v role="$role" <<'SQL'
REVOKE ALL ON SCHEMA public FROM PUBLIC;
ALTER SCHEMA public OWNER TO :"role";
SQL
done

# Nobody but the superuser may connect to the maintenance databases.
psql -v ON_ERROR_STOP=1 --username "$POSTGRES_USER" --dbname postgres <<'SQL'
REVOKE CONNECT ON DATABASE postgres FROM PUBLIC;
REVOKE CONNECT ON DATABASE template1 FROM PUBLIC;
SQL
