# روند توسعه

## پیش‌نیاز
Docker (+ compose v2)، Go 1.26، Python 3.13، Node 22 (فقط برای spectral)، openssl.

## شروع سریع

```bash
make up        # .env و گواهی dev را می‌سازد و کل استک را بالا می‌آورد
make seed      # بسته‌های نمونه + نرخ ارز و قانون قیمت نمونه — قبل از make smoke
make smoke     # معیار پذیرش فاز ۰ + identity، catalog، pricing، order، payment، provider-engine و saga سراسری (بین دو اجرا ~۱ دقیقه صبر کنید)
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

`make certs` علاوه بر کلید JWT، secret حساب‌های سرویس را می‌سازد (`infrastructure/secrets/svc-*.secret` و `service-clients.json` که فقط هش دارد — [ADR-0007](../architecture/adr-0007-service-accounts.md)). اگر استک را قبل از M1.5 ساخته‌اید، یک‌بار `make certs` اجرا کنید (scope `payments:write` به حساب order-service اضافه شد) و `MOCK_GATEWAY_SECRET` را از `.env.example` به `.env` اضافه کنید. از M1.7 حساب order-service scopeهای `payments:read`، `providers:write` و `providers:read` هم دارد: یک‌بار `make certs` و سپس restart کردن identity-service.

**سقف بازپرداخت خودکار** ([ADR-0013](../architecture/adr-0013-order-saga.md)): `AUTO_REFUND_MAX_TOMAN` در `.env` (تصمیم کارفرما: **۱۰۰,۰۰۰ تومان**؛ `0` = همه بازپرداخت‌ها با تأیید یک مدیر). تغییر آن فقط یک restart از order-service می‌خواهد، نه تغییر کد. `scripts/smoke_saga.sh` سقفِ در حال اجرا را می‌خواند و حالت مناسب را آزمایش می‌کند (`AUTO_REFUND=0` یا `1` برای اجبار).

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
| کنترل‌های ضدتقلب (مرحله ۶) | ✅ قفل ورود، سقف دستگاه و ساخت حساب، نگه‌داشتن پرداخت مشکوک، سقف سفارش و مقصد، فهرست مسدودی، ثبت غیرقابل‌ویرایش مدیر، بازپرداخت دو نفره ([ADR-0011](../architecture/adr-0011-fraud-controls.md)) — `make smoke` سبز |
| M1.6 provider-engine | ✅ با تأمین‌کننده آزمایشی و داده نمونه: ثبت قبل از ارسال، بدون تکرار خودکار، وضعیت نامعلوم = در حال بررسی، retry فقط دستی مدیر، callback امضاشده، breaker و محدودیت نرخ، تطبیق شبانه ([ADR-0012](../architecture/adr-0012-provider-engine.md)) — `make smoke` سبز |
| M1.7 اتصال Saga | ✅ رویدادهای order ↔ payment ↔ provider-engine، بررسی دوم مبلغ و توقف برای بررسی، ارسال idempotent، retry مدیر با توکن خودش، سقف بازپرداخت خودکار قابل تنظیم، صف بازپرداخت، تطبیق بانک و تطبیق سه‌طرفه شبانه ([ADR-0013](../architecture/adr-0013-order-saga.md)) — `make smoke` و `scripts/smoke_saga.sh` سبز |
| M1.8 notification-service | ✅ پیامک پرداخت، تکمیل، بررسی، شکست و بازپرداخت به فارسی، دری، پشتو و انگلیسی؛ بررسی «هنوز درست است؟» پیش از ارسال، بدون نگه‌داری شماره و متن، تکرار با backoff، ارائه‌دهنده آزمایشی ([ADR-0014](../architecture/adr-0014-notifications.md)) — `make smoke` و `scripts/smoke_notifications.sh` سبز |
| M1.9 admin-service | ✅ پنل Django: داشبورد، سفارش‌ها و اقدام‌ها، تأییدهای دونفره، پرداخت‌ها، نرخ و قیمت، کاتالوگ، تأمین‌کننده‌ها، کاربران، ریسک، دفتر رویداد، افراد؛ پنج نقش با کمترین دسترسی، ورود دومرحله‌ای اجباری، دفتر رویداد زنجیره‌ای و تغییرناپذیر ([ADR-0015](../architecture/adr-0015-admin-panel.md)) — `make test-admin` و `scripts/smoke_admin.sh` سبز |
| M1.10 E2E + داشبوردها + `make demo` | ✅ `make e2e`: مسیر موفق (پیامک زیر ۶۰ ثانیه، یک correlation_id در همه سرویس‌ها) و هفت سناریوی بخش ۴ + پرداخت ناهماهنگ (نگه‌داشتن فوری، بازگرداندن دونفره مبلغ برداشت‌شده)؛ آزمون زنده دونفره از راه پنل؛ داشبوردهای Order Funnel، Payments، Providers، Infra و هشدار سفارش گیرکرده؛ جبران تطبیق شبانه ازدست‌رفته ([ADR-0016](../architecture/adr-0016-e2e-held-payment-observability.md)) — ۳۷ بررسی سبز |

## تصمیم‌های باز (از کارفرما)

| موضوع | وضعیت فعلی در کد | تا کی |
|---|---|---|
| منبع نرخ | **تصمیم کارفرما (۲۰۲۶-۱۲):** افغانی از د افغانستان بانک، منبع دوم تومان بن‌بست، هشدار اختلاف بالای ۲٪ (`FX_REFERENCE_ALERT_BPS=200`). نرخ دستی با درخواست و تأیید دونفره در پنل. **خواندن از بن‌بست دستی است**؛ واکشی خودکار ساخته نشده (بررسی شرایط استفاده لازم است) | ✔ (خودکارسازی: تصمیم بعدی) |
| حاشیه سود و کارمزد؛ یکسان یا جدا برای هر اپراتور | فعلاً همان نمونه (تصمیم کارفرما): ۵٪ + ۵,۰۰۰ تومان. قانون جدا برای اپراتور پشتیبانی می‌شود؛ هر تغییر دونفره است | کارفرما جداگانه اعلام می‌کند |
| رند کردن | به بالا تا ۱۰۰ تومان (`ROUND_IRR_TO=1000` ریال) — مطابق خواسته | ✔ |
| **تطبیق اپراتورها، پیش‌شماره‌ها و بسته‌ها با تأمین‌کننده** | M1.6 به خواست کارفرما با تأمین‌کننده آزمایشی و داده نمونه ساخته شد. **MTN افغانستان در آوریل ۲۰۲۵ به M1 Group منتقل شد و با نام ATOMA کار می‌کند**؛ کد، نام و پیش‌شماره‌های آن باید با تأمین‌کننده واقعی تطبیق داده شود | قبل از M1.11 |
| سقف بازپرداخت خودکار | **۱۰۰,۰۰۰ تومان** (تصمیم کارفرما): تا این مبلغ بدون انسان، بالاتر با تأیید یک نفر — `AUTO_REFUND_MAX_TOMAN=100000` | ✔ |
| پنجره «در حال بررسی» پیش از ارجاع به انسان | **۱۲ ساعت** (تصمیم کارفرما) — `ESCALATE_UNKNOWN_AFTER=12h` در provider-engine. ارجاع هم ارسال دوباره یا بازپرداخت نمی‌کند | ✔ |
| نقش‌های پنل | ✔ پنج نقش پیاده شد ([ADR-0015](../architecture/adr-0015-admin-panel.md)). **فهرست افراد** (حداکثر ۲ مدیر کل، حداقل ۲ مالی) را کارفرما اعلام می‌کند | پیش از استفاده واقعی |
| شماره پشتیبانی | جای‌نگهدار `021-0000-0000` (`SUPPORT_PHONE`)؛ شماره واقعی فقط در تنظیمات عوض می‌شود | اعلام کارفرما |
| زبان پیامک | ✔ فقط انگلیسی و یک‌بخشی (`SMS_LANGUAGES=en`)؛ زیرساخت چهارزبانه آماده روشن شدن | ✔ |
| حل سفارش‌های متوقف (پرداخت یا شارژ نامتناظر) | ✔ آزادسازی دونفره در پنل (عملیات درخواست، مالی تأیید). **پرداختی که بانک با مبلغ دیگری برداشته** آزاد نمی‌شود؛ فقط بازگرداندن دونفره همان مبلغ برداشت‌شده ([ADR-0016](../architecture/adr-0016-e2e-held-payment-observability.md)) | ✔ |
| شماره کامل خریدار برای پشتیبانی | **ماسک‌شده می‌ماند** (تصمیم کارفرما، مرحله ۱۰) | ✔ |
| سقف‌های ضدتقلب (سفارش و مبلغ روزانه، مقصد، قفل ورود) | مقادیر پیش‌فرض ADR-0011، قابل تنظیم با متغیر محیطی | اعلام کارفرما |
| بازبینی متن‌های پشتو | نسخه پیشنهادی دی ۱۴۰۵ اعمال شد. دو سؤال باز (واژه «شارژ» و «بسته») و امضای بازبین پشتوزبان مانده است ([docs/i18n/pashto-review.md](../i18n/pashto-review.md)) | پیش از انتشار |
| درگاه پرداخت، تأمین‌کننده شارژ، سرویس پیامک، ATOMA | نسخه‌های آزمایشی (mock) و داده نمونه تا بستن قراردادها (تصمیم کارفرما). درگاه آزمایشی کامل است؛ درگاه واقعی فقط یک adapter تازه است ([ADR-0010](../architecture/adr-0010-payment-verification.md)) | M1.11، پس از بررسی حقوقی |
| اتصال به حساب اپ وطندار | فقط آمادگی ([ADR-0008](../architecture/adr-0008-account-linking.md)) | نسخه دوم |
| اتصال به اپ اریکه | فقط آمادگی: پیوند عمیق، کد ارجاع بی‌معنا، و در صورت تأیید وکیل API دستیار؛ بدون اشتراک داده هویتی یا مالی ([ADR-0017](../architecture/adr-0017-arika-interop.md)) | پس از تأیید حقوقی هر دو طرف |
