# روند توسعه

## پیش‌نیاز
Docker (+ compose v2)، Go 1.26، Python 3.13، Node 22 (فقط برای spectral)، openssl.

## شروع سریع

```bash
make up        # .env و گواهی dev را می‌سازد و کل استک را بالا می‌آورد
make smoke     # معیار پذیرش فاز ۰
make db-isolation
make test      # unit
make test-int  # integration با testcontainers (Postgres/Redis/RabbitMQ واقعی)
make lint      # golangci-lint + spectral + اعتبارسنجی اسکیمای رویدادها
```

| آدرس | |
|---|---|
| http://localhost:8080/api/v1/hello | Gateway → hello-service |
| https://localhost:8443 | Gateway با TLS (گواهی self-signed) |
| http://localhost:3000 | Grafana (داشبورد Platform/Infra، Explore → Tempo/Loki) |
| http://localhost:15672 | RabbitMQ |
| http://localhost:9090 | Prometheus |

رمزها در `.env` هستند (از `.env.example` ساخته می‌شود و commit نمی‌شود).

## افزودن یک سرویس Go جدید (الگو: `services/hello-service`)

1. قرارداد: `contracts/openapi/<svc>.yaml` (+ اسکیمای رویدادها) → `make lint-contracts`.
2. اسکلت: `cmd/server`, `internal/{domain,app,adapters/{http,postgres,rabbitmq,clients},config}`, `migrations/`, `Dockerfile`, `Makefile`, `go.mod` با `replace` به `../../shared/go`؛ افزودن به `go.work`.
3. سرویس در `infrastructure/docker/docker-compose.yml` (پورت 81xx، `DATABASE_URL` با یوزر خودش، `OTEL_EXPORTER_OTLP_ENDPOINT`).
4. مسیر عمومی در `infrastructure/gateway/conf.d/{upstreams,routes}.conf`.
5. target در `infrastructure/monitoring/prometheus/prometheus.yml`.
6. filter در `.github/workflows/ci.yml` (job `changes`).

## CI

`.github/workflows/ci.yml` — فقط بخش‌های تغییرکرده:
- **go** (ماتریس روی ماژول‌های تغییرکرده؛ تغییر `shared/go` همه را فعال می‌کند): golangci-lint، unit با `-race`، integration با testcontainers، build image.
- **contracts**: spectral + اعتبارسنجی اسکیمای رویدادها و مثال‌ها.
- **infra**: `docker compose config`، `nginx -t`، shellcheck.
- **admin**: ruff + pytest (وقتی admin-service ساخته شد).

## وضعیت

| مرحله | وضعیت |
|---|---|
| فاز ۰ (M0.1–M0.6) | ✅ انجام شد — `make smoke` سبز |
| فاز ۱ | منتظر تأیید برای شروع M1.1 (identity-service) |
