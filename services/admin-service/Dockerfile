# Build context: services/admin-service
FROM python:3.13-slim AS build
WORKDIR /app
ENV PIP_NO_CACHE_DIR=1 PIP_DISABLE_PIP_VERSION_CHECK=1
COPY requirements.txt .
RUN python -m venv /venv && /venv/bin/pip install -r requirements.txt
COPY . .
# Static files with the prod storage (hashed names + manifest). The secrets
# here are random throwaway values that exist only during this step.
RUN DJANGO_SECRET_KEY="$(/venv/bin/python -c 'import secrets;print(secrets.token_hex(32))')" \
    FIELD_ENCRYPTION_KEY="$(/venv/bin/python -c 'import secrets;print(secrets.token_hex(32))')" \
    SERVICE_CLIENT_SECRET=build-only \
    /venv/bin/python manage.py collectstatic --noinput --settings=config.settings.prod >/dev/null

FROM python:3.13-slim
RUN groupadd --system app && useradd --system --gid app --no-create-home app
WORKDIR /app
COPY --from=build /venv /venv
COPY --from=build /app /app
ENV PATH=/venv/bin:$PATH PYTHONDONTWRITEBYTECODE=1 PYTHONUNBUFFERED=1 DJANGO_SETTINGS_MODULE=config.settings.prod
USER app
EXPOSE 8000
ENTRYPOINT ["/app/entrypoint.sh"]
