#!/bin/sh
# Migrations, then the first superadmin if a bootstrap password is given
# (no-op once one exists), then gunicorn.
set -eu
python manage.py migrate --noinput
if [ -n "${ADMIN_BOOTSTRAP_PASSWORD_FILE:-}" ] && [ -f "$ADMIN_BOOTSTRAP_PASSWORD_FILE" ]; then
  python manage.py create_superadmin --username "${ADMIN_BOOTSTRAP_USERNAME:-superadmin}"
fi
exec gunicorn config.wsgi:application --bind 0.0.0.0:8000 --workers "${GUNICORN_WORKERS:-3}" \
  --access-logfile - --forwarded-allow-ips "${FORWARDED_ALLOW_IPS:-127.0.0.1}"
