# روند توسعه

## پیش‌نیاز
Docker (+ compose v2)، Go 1.26، Python 3.13، Node 22 (فقط برای spectral)، openssl.

## شروع سریع

```bash
make up        # .env و گواهی dev را می‌سازد و کل استک را بالا می‌آورد
make seed      # بسته‌های نمونه + نرخ ارز و قانون قیمت نمونه — قبل از make smoke
make smoke     # معیار پذیرش فاز ۰ + جریان identity، catalog، pricing و order (بین دو اجرا ~۱ دقیقه صبر کنید)
make db-isolation
make test      # unit
make test-int  # integration با testcontainers (Postgres/Redis/RabbitMQ واقعی)
make lint      # golangci-lint + spectral + اعتبارسنجی اسکیمای رویدادها
```

| آدرس | |
|---|---|
| http://localhost:8080/api/v1/hello | Gateway → hello-service |
| http://localhost:8080/demo/ | دموی وب (فقط dev): ورود با OTP → تشخیص اپراتور → بسته‌ها → قیمت تومانی. کد OTP در dev از صندوق پیامک آزمایشی: `curl -G localhost:8101/internal/v1/dev/sms/last --data-urlencode phone=+98912…` |
| https://localhost:8443 | Gateway با TLS (گواهی self-signed) |
| http://localhost:8080/api/v1/auth/otp/request | Gateway → identity-service ([ADR-0006](../architecture/adr-0006-authentication.md)) |
| http://localhost:8101/internal/v1/dev/sms/last?phone= | صندوق mock SMS (فقط dev، از Gateway در دسترس نیست) |
| http://localhost:3000 | Grafana (داشبورد Platform/Infra، Explore → Tempo/Loki) |
| http://localhost:15672 | RabbitMQ |
| http://localhost:9090 | Prometheus |

`make certs` علاوه بر کلید JWT، secret حساب‌های سرویس را می‌سازد (`infrastructure/secrets/svc-*.secret` و `service-clients.json` که فقط هش دارد — [ADR-0007](../architecture/adr-0007-service-accounts.md)). اگر استک را قبل از M1.5 ساخته‌اید، یک‌بار `make certs` اجرا کنید (scope `payments:write` به حساب order-service اضافه شد) و `MOCK_GATEWAY_SECRET` را از `.env.example` به `.env` اضافه کنید.

رمزها در `.env` هستند (از `.env.example` ساخته می‌شود و commit نمی‌شود؛ `make env` کلیدهای جدید `.env.example` را به `.env` موجود اضافه می‌کند). کلید امضای JWT در `infrastructure/secrets/identity-jwt.pem` با `make certs` ساخته می‌شود (gitignore).

> **ارتقا از فاز ۰:** definitions رابیت حالا با سرویس یک‌باره `rabbitmq-init` بارگذاری می‌شود (بارگذاری در زمان boot باعث می‌شد یوزر پیش‌فرض ساخته نشود). اگر volume قدیمی دارید یک‌بار `make clean && make up` اجرا کنید (یا `docker volume rm platform_rabbitdata`).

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
| M1.1 identity-service | ✅ OTP، JWT/JWKS، refresh rotation، profile، mock SMS — `make smoke` سبز |
| M1.2 catalog-service | ✅ اپراتورها، تشخیص اپراتور، بسته‌ها، کش Redis، seed — `make smoke` سبز |
| M1.3 pricing-service | ✅ نرخ ارز، قوانین قیمت، quote ده‌دقیقه‌ای یک‌بارمصرف، seed — `make smoke` سبز |
| M1.4 order-service | ✅ state machine، ثبت سفارش idempotent، timeline، لغو، retry/refund ادمین، outbox، لغو خودکار ۳۰ دقیقه‌ای — `make smoke` سبز |
| M1.5 payment-service | ✅ payment intent، درگاه آزمایشی با صفحه بانک، callback امضاشده، verify سمت سرور، job verify، بازپرداخت idempotent، `POST /orders/{id}/pay` — `make smoke` سبز |
| M1.6 provider-engine | منتظر تأیید — پیش‌نیاز: تطبیق اپراتورها و بسته‌ها با تأمین‌کننده (پایین) |

## تصمیم‌های باز (از کارفرما)

| موضوع | وضعیت فعلی در کد | تا کی |
|---|---|---|
| منبع نرخ افغانی به تومان و تعداد ثبت در روز | نرخ نمونه `manual:sample` (seed) | اعلام کارفرما |
| حاشیه سود و کارمزد؛ یکسان یا جدا برای هر اپراتور | قانون سراسری نمونه: ۵٪ + ۵,۰۰۰ تومان. قانون جدا برای اپراتور از قبل پشتیبانی می‌شود | اعلام کارفرما |
| رند کردن | به بالا تا ۱۰۰ تومان (`ROUND_IRR_TO=1000` ریال) — مطابق خواسته | ✔ |
| **تطبیق اپراتورها، پیش‌شماره‌ها و بسته‌ها با تأمین‌کننده** | داده مرجع نمونه. **MTN افغانستان در آوریل ۲۰۲۵ به M1 Group منتقل شد و با نام ATOMA کار می‌کند**؛ کد، نام و پیش‌شماره‌های آن باید با تأمین‌کننده تطبیق داده شود | **قبل از شروع M1.6** |
| بازبینی متن‌های پشتو | پیش‌نویس در [docs/i18n/pashto-review.md](../i18n/pashto-review.md) | بازبین پشتوزبان |
| درگاه پرداخت، تأمین‌کننده شارژ، سرویس پیامک | نسخه‌های آزمایشی (mock). درگاه آزمایشی کامل است؛ درگاه واقعی فقط یک adapter تازه است ([ADR-0010](../architecture/adr-0010-payment-verification.md)) | M1.11، پس از بررسی حقوقی |
| اتصال به حساب اپ وطندار | فقط آمادگی ([ADR-0008](../architecture/adr-0008-account-linking.md)) | نسخه دوم |
