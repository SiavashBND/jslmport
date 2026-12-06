# CLAUDE.md — پلتفرم خدمات و تجارت ایران و افغانستان

> این فایل راهنمای Claude Code برای ساخت **فاز ۰ و فاز ۱ (MVP)** است.
> بخش «رودمپ بلندمدت» در انتهای فایل فقط برای آگاهی از جهت کلی پروژه است؛
> **تا وقتی صریحاً خواسته نشده، هیچ چیزی از فازهای ۲ به بعد پیاده‌سازی نشود.**

---

## 0. خلاصه برای Claude Code

| مورد | مقدار |
|---|---|
| هدف MVP | یک جریان کامل و واقعی: **کاربر در ایران → خرید شارژ / بسته اینترنت برای شماره افغانستان → پرداخت → ارسال به تأمین‌کننده → تکمیل → اعلان** |
| زبان هسته | Go (1.23+) |
| پنل مدیریت | Django 5 + DRF + Django Admin |
| دیتابیس | PostgreSQL 16 — یک کلاستر، **یک database جدا برای هر سرویس** |
| Cache / OTP / Rate limit | Redis 7 |
| Message broker | RabbitMQ 3.13 (exchange از نوع topic) |
| Gateway | Nginx (یا Kong) — Gateway اختصاصی نساز |
| API عمومی | REST + OpenAPI 3.1 |
| ارتباط داخلی | REST (gRPC فعلاً نه) + رویداد روی RabbitMQ |
| محیط توسعه | Docker Compose |
| مانیتورینگ | OpenTelemetry + Prometheus + Grafana + Loki |
| مخزن | Monorepo، ولی build/test/migration/deploy مستقل برای هر سرویس |

### قوانین غیرقابل مذاکره (همیشه رعایت شود)

1. **هر سرویس مالک داده خودش است.** هیچ سرویسی به database سرویس دیگر وصل نمی‌شود — حتی وقتی روی یک کلاستر هستند. هر سرویس یوزر Postgres جدا دارد که فقط به database خودش دسترسی دارد.
2. ارتباط بین سرویس‌ها فقط از طریق **API رسمی** یا **Event**.
3. **Idempotency** برای ایجاد سفارش، ایجاد پرداخت، تأیید پرداخت و ارسال به تأمین‌کننده اجباری است (`Idempotency-Key` header).
4. انتشار رویداد فقط با الگوی **Transactional Outbox**؛ مصرف‌کننده‌ها باید Idempotent باشند (جدول `processed_events`).
5. **قیمت هنگام خرید Snapshot می‌شود**؛ تغییر نرخ ارز هرگز سفارش قدیمی را تغییر نمی‌دهد.
6. **تأیید پرداخت هرگز بر اساس redirect مرورگر نیست**؛ فقط با verify سمت سرور با درگاه.
7. پنل Django **هرگز** مستقیم جداول سرویس‌های Go را نمی‌خواند یا تغییر نمی‌دهد؛ فقط از API داخلی.
8. مبالغ پولی هرگز `float` نیستند: `BIGINT` به کوچک‌ترین واحد + کد ارز (ISO 4217: `IRR`, `AFN`, `USD`).
9. لاگ‌ها اطلاعات حساس را Mask می‌کنند (شماره تلفن: `+98912***4567`، توکن‌ها، کلید API، اطلاعات کارت).
10. هر درخواست `X-Request-ID` و `traceparent` دارد و در تمام سرویس‌ها و رویدادها منتقل می‌شود.

### کارهایی که در MVP انجام نمی‌دهیم

- کیف پول، نگهداری موجودی کاربر، تبدیل ارز به‌عنوان خدمت، انتقال وجه بین‌مرزی
  (نیازمند مجوز و تأیید حقوقی در هر دو کشور — **پیاده‌سازی نکن**)
- Ledger کامل دوطرفه، Settlement، Marketplace، Logistics، CRM، Reporting سنگین
- Kubernetes، Temporal، gRPC، ClickHouse
- Shared library بزرگ با منطق تجاری مشترک

---

## 1. ساختار Repository (MVP)

```
platform/
├── services/
│   ├── identity-service/        # Go — احراز هویت + ماژول profile (schema جدا)
│   ├── catalog-service/         # Go — اپراتورها، بسته‌ها، محصولات
│   ├── pricing-service/         # Go — نرخ ارز، قوانین قیمت، quote
│   ├── order-service/           # Go — چرخه عمر سفارش + State Machine + Saga ساده
│   ├── payment-service/         # Go — Payment Intent، درگاه‌ها، callback
│   ├── provider-engine/         # Go — قرارداد استاندارد تأمین‌کننده + adapterها
│   ├── notification-service/    # Go — SMS / Push (worker)
│   └── admin-service/           # Django — Back office
├── infrastructure/
│   ├── docker/                  # docker-compose.yml, init-db scripts
│   ├── gateway/                 # nginx.conf
│   ├── monitoring/              # prometheus.yml, grafana dashboards, loki
│   └── messaging/               # rabbitmq definitions.json
├── contracts/
│   ├── openapi/                 # یک فایل yaml برای هر سرویس
│   └── events/                  # JSON Schema هر رویداد
├── shared/
│   ├── go/                      # فقط کتابخانه‌های فنی کوچک (لاگ، trace، outbox، idempotency، errors)
│   └── python/                  # کلاینت‌های API داخلی برای Django
├── scripts/                     # seed، تولید کلاینت از OpenAPI، اسکریپت دمو
├── docs/
│   ├── architecture/            # ADRها (docs/architecture/adr-XXXX-*.md)
│   ├── api/
│   ├── database/
│   └── workflows/
├── Makefile
└── CLAUDE.md
```

> ماژول User Profile در MVP داخل `identity-service` با schema جدای `profile` زندگی می‌کند (مرز مالکیت مشخص، deployment مشترک). در آینده قابل جداسازی است.

### ساختار داخلی هر سرویس Go

```
<service>/
├── cmd/server/main.go
├── internal/
│   ├── domain/          # entityها، قوانین، state machine — بدون وابستگی به DB/HTTP
│   ├── app/             # use caseها (service layer)
│   ├── adapters/
│   │   ├── http/        # handlerها، DTO، validation
│   │   ├── postgres/    # repositoryها (sqlc یا pgx)
│   │   ├── rabbitmq/    # publisher / consumer
│   │   └── clients/     # کلاینت HTTP سرویس‌های دیگر
│   └── config/
├── migrations/          # golang-migrate (NNNN_name.up.sql / .down.sql)
├── api/openapi.yaml     # symlink یا کپی از contracts/openapi
├── Dockerfile           # multi-stage، distroless
└── Makefile
```

کتابخانه‌های پیشنهادی Go: `chi` (router)، `pgx/v5` + `sqlc`، `golang-migrate`، `rabbitmq/amqp091-go`، `slog` (structured log)، `go.opentelemetry.io/otel`، `go-playground/validator`، `testcontainers-go` برای تست Integration.
Dependency Injection: دستی در `main.go` (بدون فریم‌ورک).

### ساختار Django

```
admin-service/
├── config/              # settings (base/dev/prod)، urls
├── apps/
│   ├── accounts/        # ادمین‌ها، نقش‌ها، Audit Log
│   ├── orders/          # نمای سفارش‌ها (از API)، اکشن‌های retry/cancel/refund
│   ├── catalog_admin/   # مدیریت اپراتور و بسته (از API catalog)
│   ├── pricing_admin/   # ثبت نرخ ارز و قوانین (از API pricing)
│   └── providers_admin/ # وضعیت و health تأمین‌کننده‌ها
├── clients/             # کلاینت‌های API داخلی (از shared/python)
└── services/            # Service layer — منطق تجاری اینجا، نه در view
```

Django database خودش فقط برای: کاربران ادمین، نقش‌ها، Audit Log، تنظیمات پنل.

---

## 2. سرویس‌های MVP — مسئولیت، داده، API

> تمام مسیرها با پیشوند نسخه: `/api/v1/...` (عمومی از طریق Gateway) و `/internal/v1/...` (فقط شبکه داخلی).

### 2.1 identity-service (Go)

مسئولیت: ثبت‌نام/ورود با شماره تلفن و OTP، JWT، نقش‌ها، دستگاه‌ها، پروفایل و آدرس.

جداول (`identity` db):
- `users(id uuid pk, phone_e164 unique, status, country_code, created_at)`
- `roles`, `user_roles`, `permissions`, `role_permissions`
- `sessions(id, user_id, device_id, refresh_token_hash, expires_at, revoked_at)`
- `devices(id, user_id, name, platform, last_seen_at)`
- schema `profile`: `profiles(user_id pk, full_name, language, notification_prefs jsonb)`, `addresses(...)`

OTP: در Redis، کلید `otp:{phone}` با TTL دو دقیقه، حداکثر ۵ تلاش، rate limit ارسال: ۱ در ۶۰ ثانیه و ۵ در ساعت برای هر شماره و IP. کد OTP هش‌شده ذخیره شود.
توکن: Access JWT (۱۵ دقیقه، امضای RS256 — کلید عمومی از `/.well-known/jwks.json`)، Refresh token تصادفی (۳۰ روز، فقط هش در DB، rotation در هر refresh).

API:
```
POST /api/v1/auth/otp/request      {phone}
POST /api/v1/auth/otp/verify       {phone, code, device} -> {access_token, refresh_token}
POST /api/v1/auth/refresh
POST /api/v1/auth/logout
GET  /api/v1/users/me
GET  /api/v1/users/me/permissions
GET  /api/v1/profiles/me           PUT /api/v1/profiles/me
GET  /api/v1/profiles/me/addresses POST /api/v1/profiles/me/addresses
GET  /.well-known/jwks.json
```
(`register` و `login` جدا لازم نیست؛ verify اولین بار کاربر را می‌سازد.)

رویداد: `UserRegistered`.

### 2.2 catalog-service (Go)

مسئولیت: اپراتورهای افغانستان، دسته‌ها، بسته‌های اینترنت و شارژ، وضعیت انتشار.

جداول:
- `categories(id, slug, name_fa, name_prs, name_en, parent_id)`
- `operators(id, code, name, country_code, msisdn_prefixes text[], logo_url, active)` — مثلاً Roshan, AWCC, Etisalat, MTN/Salaam (لیست نهایی با تأمین‌کننده تأیید شود)
- `products(id, category_id, operator_id, type ['airtime','data_bundle'], name_*, face_value bigint, face_currency, data_mb, validity_days, status ['draft','published','archived'], attributes jsonb)`
- `product_provider_map(product_id, provider_code, provider_sku, priority, active)` — فقط مرجع؛ منطق انتخاب در provider-engine است

API:
```
GET  /api/v1/catalog/categories
GET  /api/v1/catalog/operators?country=AF
GET  /api/v1/catalog/operators/detect?msisdn=+9379...   # تشخیص اپراتور از پیش‌شماره
GET  /api/v1/catalog/products?operator=&type=
GET  /api/v1/catalog/products/{id}
POST /internal/v1/catalog/products     PUT /internal/v1/catalog/products/{id}
```
کش: لیست محصولات منتشرشده در Redis (TTL پنج دقیقه، invalidate هنگام تغییر).

### 2.3 pricing-service (Go)

مسئولیت: نرخ تبدیل ارز، حاشیه سود، کمیسیون، تخفیف ساده، **صدور Quote با تاریخ انقضا**.

جداول:
- `fx_rates(id, base, quote, rate numeric(20,8), source, recorded_at, valid_from, valid_until, created_by)` — **نرخ بدون منبع و زمان اعتبار ثبت نمی‌شود**
- `pricing_rules(id, scope ['global','country','operator','product'], scope_ref, margin_bps, fixed_fee, fee_currency, priority, active, valid_from, valid_until)`
- `quotes(id, user_id, product_id, face_value, face_currency, pay_amount, pay_currency, fx_rate_id, fx_rate, breakdown jsonb, expires_at, consumed_at)`

قوانین:
- Quote یک بار مصرف و ۱۰ دقیقه معتبر.
- `breakdown` شامل: قیمت پایه، نرخ ارز + منبع، حاشیه، کارمزد، تخفیف، مبلغ نهایی.
- گرد کردن: مبلغ نهایی IRR به بالا تا مضرب ۱۰۰۰ ریال (قابل تنظیم).

API:
```
POST /api/v1/pricing/quote            {product_id, pay_currency} -> quote
GET  /api/v1/pricing/rates
POST /internal/v1/pricing/quotes/{id}/consume   # فقط order-service، idempotent
POST /internal/v1/pricing/rates      POST /internal/v1/pricing/rules
```

### 2.4 order-service (Go) — هماهنگ‌کننده

مسئولیت: چرخه عمر سفارش، snapshot قیمت، state machine، Saga ساده (Orchestration).
**مالک پول یا حسابداری نیست.**

جداول:
- `orders(id uuid, order_no unique, user_id, status, product_snapshot jsonb, price_snapshot jsonb, recipient_msisdn, pay_amount, pay_currency, payment_id, provider_request_id, failure_reason, idempotency_key unique(user_id, key), version int, created_at, updated_at)`
- `order_status_history(id, order_id, from_status, to_status, reason, actor ['system','user','admin'], actor_id, created_at)`
- `outbox(id, aggregate_id, event_type, payload jsonb, created_at, published_at)`
- `processed_events(event_id pk, processed_at)`

State Machine (تنها مرجع؛ در `internal/domain/order_state.go` تعریف و تست کامل شود):

```
Created ──► AwaitingPayment ──► Paid ──► Processing ──► Completed
   │              │                         │
   │              ├──► PaymentFailed        ├──► SupplierFailed ──► RefundPending ──► Refunded
   └──► Cancelled ◄┘ (فقط قبل از Paid)       │                        │
                                             └──(retry با provider دیگر)┘
```

انتقال‌های مجاز (هر چیز دیگر خطای `INVALID_TRANSITION`):
| از | به | محرک |
|---|---|---|
| Created | AwaitingPayment | ساخت Payment Intent موفق |
| Created / AwaitingPayment | Cancelled | کاربر یا ادمین، یا انقضای ۳۰ دقیقه‌ای |
| AwaitingPayment | Paid | رویداد `PaymentSucceeded` |
| AwaitingPayment | PaymentFailed | رویداد `PaymentFailed` |
| Paid | Processing | ارسال به provider-engine |
| Processing | Completed | `SupplierOrderSucceeded` |
| Processing | SupplierFailed | `SupplierOrderFailed` بعد از اتمام retry و fallback |
| SupplierFailed | Processing | retry دستی ادمین |
| SupplierFailed | RefundPending | خودکار یا ادمین |
| RefundPending | Refunded | `RefundCompleted` |

Optimistic locking با ستون `version`. هر انتقال = یک تراکنش DB شامل update + history + outbox.

API:
```
POST /api/v1/orders            Header: Idempotency-Key   {quote_id, recipient_msisdn}
GET  /api/v1/orders/{id}
GET  /api/v1/orders?status=&cursor=
POST /api/v1/orders/{id}/cancel
GET  /api/v1/orders/{id}/timeline
POST /api/v1/orders/{id}/pay   -> {payment_id, redirect_url}
POST /internal/v1/orders/{id}/retry     POST /internal/v1/orders/{id}/refund   # فقط admin
```

### 2.5 payment-service (Go)

مسئولیت: Payment Intent، اتصال به درگاه‌های مجاز از طریق **Adapter**، callback، verify، refund.

```go
type Gateway interface {
    Code() string
    CreatePayment(ctx, req CreatePaymentReq) (CreatePaymentRes, error) // redirect URL + authority
    Verify(ctx, authority string, amount Money) (VerifyRes, error)    // سمت سرور
    Refund(ctx, ref string, amount Money) (RefundRes, error)
}
```
- در MVP: `mockgateway` (برای dev و دمو، با صفحه پرداخت ساختگی) + یک adapter واقعی برای درگاه پرداخت ایرانی مجاز که کارفرما انتخاب می‌کند.
- جداول: `payment_intents`, `payment_attempts`, `gateway_callbacks(raw payload, signature_valid, received_at)`, `refunds`, `outbox`, `processed_events`.
- اگر کاربر callback را دریافت نکرد: job دوره‌ای برای verify intentهای معلق بیش از ۱۵ دقیقه.

API:
```
POST /internal/v1/payments/intents         Header: Idempotency-Key
GET  /internal/v1/payments/{id}
POST /api/v1/payments/callbacks/{provider}  # عمومی، اعتبارسنجی امضا/IP
POST /internal/v1/payments/{id}/refund
```
رویدادها: `PaymentSucceeded`, `PaymentFailed`, `RefundCompleted`.

> **Ledger در MVP:** سرویس Ledger ساخته نمی‌شود، اما تمام رویدادهای مالی با شناسه یکتا، مبلغ، ارز و مرجع منتشر و ذخیره می‌شوند تا در فاز ۲ بتوان آن‌ها را **replay** کرد و دفترکل را از ابتدا ساخت.

### 2.6 provider-engine (Go)

مسئولیت: قرارداد استاندارد تأمین‌کننده؛ order-service هیچ منطق مخصوص هیچ تأمین‌کننده‌ای ندارد.

```go
type Provider interface {
    Code() string
    GetProducts(ctx) ([]ProviderProduct, error)
    GetPrices(ctx) ([]ProviderPrice, error)
    CreateOrder(ctx, req TopupRequest) (ProviderOrder, error) // req شامل idempotency ref
    GetOrderStatus(ctx, ref string) (ProviderOrder, error)
    CancelOrder(ctx, ref string) error
    ParseCallback(ctx, r *http.Request) (ProviderOrder, error)
    Health(ctx) error
}
```

- در MVP: `mockprovider` (قابل تنظیم برای موفقیت/شکست/تأخیر — برای تست و دمو) + adapter اولین تأمین‌کننده واقعی شارژ افغانستان.
  ⚠️ انتخاب تأمین‌کننده واقعی نیازمند بررسی قرارداد و الزامات حقوقی/تحریم است؛ کد فقط به interface وابسته است.
- انتخاب provider: بر اساس `priority` در `product_provider_map` + سلامت (health) + circuit breaker. در صورت شکست قطعی، fallback به provider بعدی.
- قابلیت‌ها: Timeout (هشت ثانیه)، Retry با Exponential Backoff + jitter (حداکثر ۳ بار، فقط برای خطاهای retryable)، Circuit Breaker (`sony/gobreaker`)، Rate Limit برای هر provider، Health check دوره‌ای، لاگ request/response با حذف اطلاعات حساس.
- **مدل استاندارد خطا** (هرگز خطای خام provider بیرون نرود):
  `INVALID_MSISDN`, `OPERATOR_UNAVAILABLE`, `INSUFFICIENT_PROVIDER_BALANCE`, `PRODUCT_UNAVAILABLE`, `TIMEOUT`, `DUPLICATE`, `UNKNOWN` + فیلد `retryable bool`.
- وضعیت نامشخص (timeout بعد از ارسال): **دوباره سفارش نده**؛ با `GetOrderStatus` polling کن تا وضعیت قطعی شود.

جداول: `provider_requests(id, order_id, provider_code, attempt, request_ref unique, status, normalized_error, raw_response_redacted jsonb, latency_ms, created_at)`, `provider_health`, `outbox`, `processed_events`.

API داخلی:
```
POST /internal/v1/providers/orders             # انتخاب خودکار provider
GET  /internal/v1/providers/orders/{id}
GET  /internal/v1/providers/{provider}/products
POST /api/v1/providers/{provider}/callbacks    # عمومی، با اعتبارسنجی
GET  /internal/v1/providers/health
```
رویدادها: `SupplierOrderCreated`, `SupplierOrderSucceeded`, `SupplierOrderFailed`.

### 2.7 notification-service (Go)

Worker که به رویدادها گوش می‌دهد و SMS/Push ارسال می‌کند. قالب پیام‌ها در MVP فایل‌های ثابت (fa / prs / en) — مدیریت قالب از Django در فازهای بعد.
Adapter: `SMSSender` (mock + یک ارائه‌دهنده SMS ایرانی)، `PushSender` (FCM).
جدول: `notifications(id, user_id, channel, template, status, attempts, sent_at)`, `processed_events`.

### 2.8 admin-service (Django)

صفحات MVP:
- داشبورد: سفارش‌های امروز، نرخ موفقیت، سفارش‌های گیرکرده (`Processing` بیش از ۱۰ دقیقه، `SupplierFailed`)
- لیست/جزئیات سفارش + timeline + اکشن‌های Retry / Cancel / Refund (از API داخلی)
- بررسی پرداخت‌ها
- مدیریت اپراتور و بسته
- ثبت نرخ ارز (منبع + اعتبار الزامی) و قوانین قیمت
- وضعیت تأمین‌کننده‌ها
- کاربران (فقط مشاهده)

الزامات: RBAC (نقش‌ها: `superadmin`, `ops`, `finance`, `support`)، **Audit Log برای هر اکشن ادمین** (چه کسی، چه چیزی، قبل/بعد، IP، زمان)، 2FA برای ادمین‌ها.
احراز هویت Django با سرویس‌های Go: توکن سرویس (service account JWT با scope `admin`).

---

## 3. رویدادها (Event Contracts)

Exchange: `platform.events` (topic). Routing key: `<service>.<event>` مثل `payment.payment_succeeded`.
هر صف DLQ دارد (`<queue>.dlq`) و retry با تأخیر (۳ بار).

Envelope استاندارد (JSON Schema در `contracts/events/`):
```json
{
  "event_id": "uuid",
  "event_type": "PaymentSucceeded",
  "event_version": 1,
  "occurred_at": "2026-12-06T10:00:00Z",
  "producer": "payment-service",
  "correlation_id": "uuid",
  "trace_parent": "00-...",
  "aggregate_id": "payment uuid",
  "payload": { }
}
```

رویدادهای MVP:
| رویداد | تولیدکننده | مصرف‌کننده‌ها |
|---|---|---|
| UserRegistered | identity | notification |
| OrderCreated | order | — (برای گزارش آینده) |
| PaymentSucceeded | payment | order, notification |
| PaymentFailed | payment | order, notification |
| OrderProcessing | order | notification |
| SupplierOrderCreated | provider-engine | order |
| SupplierOrderSucceeded | provider-engine | order |
| SupplierOrderFailed | provider-engine | order |
| OrderCompleted | order | notification |
| RefundRequested | order | payment |
| RefundCompleted | payment | order, notification |

Outbox relay: goroutine در هر سرویس که هر ۵۰۰ms رکوردهای منتشرنشده را با `SELECT ... FOR UPDATE SKIP LOCKED` می‌خواند و publish (با publisher confirms) می‌کند.

---

## 4. جریان کامل سفارش MVP (Happy Path)

```
App ──► Gateway ──► identity      : OTP → JWT
App ──► catalog                   : operators/detect + products
App ──► pricing   POST /quote     : quote (۱۰ دقیقه اعتبار)
App ──► order     POST /orders    : Created  (consume quote + snapshot)
App ──► order     POST /orders/{id}/pay
          order ──► payment POST intents → AwaitingPayment → redirect_url
User ──► Gateway درگاه ──► callback ──► payment : verify سمت سرور
          payment ──(PaymentSucceeded)──► order : Paid → Processing
          order ──► provider-engine POST orders
          provider-engine ──► Provider adapter ──► (SupplierOrderSucceeded)
          order : Completed ──(OrderCompleted)──► notification : SMS
```

شناسه‌های `order_id`, `payment_id`, `provider_request_id` و `correlation_id` در هر سه سرویس ذخیره و به هم لینک می‌شوند. `GET /orders/{id}/timeline` کل مسیر را نشان می‌دهد.

مسیرهای شکست که باید تست شوند:
1. پرداخت ناموفق یا لغو در درگاه → `PaymentFailed`
2. callback نرسید → job verify آن را پیدا می‌کند
3. callback تکراری → idempotent، بدون اثر دوم
4. provider اول timeout → polling وضعیت → در صورت شکست قطعی fallback به provider دوم
5. همه providerها شکست → `SupplierFailed` → `RefundPending` → `Refunded`
6. ارسال دوباره `POST /orders` با همان Idempotency-Key → همان سفارش برگردد
7. Quote منقضی‌شده → خطای `QUOTE_EXPIRED`

---

## 5. استانداردهای API

- JSON با `snake_case`. زمان‌ها ISO-8601 UTC.
- پول: `{"amount": 1250000, "currency": "IRR"}` (عدد صحیح در کوچک‌ترین واحد).
- Pagination: cursor-based (`?cursor=&limit=`، حداکثر ۱۰۰).
- خطا (یکسان در همه سرویس‌ها، Go و Django):
```json
{ "error": { "code": "QUOTE_EXPIRED", "message": "…", "details": {}, "request_id": "…" } }
```
- کدهای HTTP: 400 validation، 401، 403، 404، 409 conflict / invalid transition / idempotency mismatch، 422 business rule، 429، 5xx.
- `Idempotency-Key`: در Redis + DB ذخیره؛ اگر بدنه درخواست با کلید قبلی فرق کند → 409.
- هر سرویس: `GET /healthz` (liveness)، `GET /readyz` (DB + broker)، `GET /metrics`.
- OpenAPI **قبل از کد** نوشته می‌شود (contract-first) و در CI lint می‌شود (`spectral`).

---

## 6. امنیت (از روز اول)

- TLS در Gateway؛ شبکه داخلی Docker جدا از شبکه عمومی.
- Secretها در `.env` فقط برای dev (در `.gitignore`)؛ در staging/prod از Docker secrets یا Vault. **هیچ secretی commit نشود.**
- Rate limit در Gateway (عمومی) و در identity (OTP).
- Validation امضا/HMAC و whitelist IP برای callbackهای درگاه و provider.
- رمزنگاری فیلدهای حساس در DB (کلید API تأمین‌کننده‌ها: AES-GCM با کلید از secret store).
- محدودیت دسترسی DB: یک یوزر Postgres برای هر سرویس.
- Backup روزانه Postgres + تست بازیابی ماهانه (اسکریپت در `scripts/`).
- Audit log برای تمام اکشن‌های ادمین.

---

## 7. Observability

- لاگ JSON با فیلدهای ثابت: `ts, level, service, request_id, trace_id, correlation_id, user_id?, order_id?, msg`.
- OpenTelemetry برای HTTP، DB، RabbitMQ (propagation در header پیام).
- متریک‌های اجباری: `http_request_duration_seconds`, `http_requests_total{code}`, `orders_total{status}`, `payment_success_ratio`, `provider_requests_total{provider,result}`, `provider_latency_seconds`, `outbox_pending`, `rabbitmq_queue_depth`, `retries_total`.
- داشبورد Grafana: «Order Funnel»، «Providers»، «Payments»، «Infra».
- Alert: نرخ موفقیت provider زیر ۹۰٪ در ۱۰ دقیقه، `outbox_pending` بیش از ۱۰۰۰، سفارش گیرکرده.

---

## 8. تست

- Unit: domain و state machine با پوشش ۹۰٪ به بالا (table-driven).
- Integration: با `testcontainers-go` (Postgres، Redis، RabbitMQ واقعی).
- Contract: اعتبارسنجی پاسخ‌ها با OpenAPI و رویدادها با JSON Schema.
- E2E: اسکریپت `scripts/e2e_topup.sh` که کل جریان را با mock gateway و mock provider اجرا می‌کند، به‌علاوه سناریوهای شکست بخش ۴.
- Django: `pytest-django`، mock کردن کلاینت‌های API.

---

## 9. دستورات (Makefile ریشه)

```
make up            # docker compose up -d (کل استک)
make down
make migrate       # migration همه سرویس‌ها
make seed          # اپراتورها، بسته‌های نمونه، نرخ ارز، ادمین پیش‌فرض
make test          # unit همه سرویس‌ها
make test-int      # integration
make e2e           # جریان کامل شارژ
make lint          # golangci-lint + ruff + spectral
make gen           # تولید کد از OpenAPI (oapi-codegen) و sqlc
make demo          # up + seed + باز کردن پنل و اپ دمو
```

پورت‌های dev: Gateway `8080`، Admin `8000`، RabbitMQ UI `15672`، Grafana `3000`، Prometheus `9090`، هر سرویس Go `81xx`.

---

## 10. برنامه اجرا — فاز ۰ و فاز ۱

> Claude Code: **مرحله به مرحله** پیش برو. در پایان هر مرحله تست‌ها سبز باشند، `docs/` به‌روز شود و یک خلاصه کوتاه از تغییرات بده. بدون تأیید سراغ مرحله بعد نرو.

### فاز ۰ — Foundation

- [x] **M0.1** اسکلت monorepo، Makefile، `.editorconfig`, `.gitignore`, `.env.example`
- [x] **M0.2** `docker-compose.yml`: Postgres (+ اسکریپت ساخت database و یوزر برای هر سرویس)، Redis، RabbitMQ (+ definitions)، Nginx، Prometheus، Grafana، Loki
- [x] **M0.3** `shared/go`: logger (slog)، otel setup، middleware (request-id, recover, logging)، error model، idempotency، outbox relay، consumer با processed_events، کلاینت HTTP با timeout/retry
- [x] **M0.4** `contracts/`: OpenAPI همه سرویس‌های MVP + JSON Schema رویدادها
- [x] **M0.5** CI (GitHub Actions): lint، test، build image برای هر سرویس فقط وقتی مسیر آن تغییر کرده
- [x] **M0.6** ADRهای اولیه: انتخاب Go/Django، database-per-service، outbox، مدل پول
- **معیار پذیرش:** `make up` کل زیرساخت را بالا می‌آورد؛ یک سرویس hello-world Go از Gateway در دسترس است و trace آن در Grafana دیده می‌شود.

### فاز ۱ — MVP

- [x] **M1.1** identity-service: OTP، JWT، refresh، profile — + mock SMS
- [ ] **M1.2** catalog-service: اپراتورها، تشخیص اپراتور، بسته‌ها + seed
- [ ] **M1.3** pricing-service: نرخ ارز، قوانین، quote با انقضا و consume
- [ ] **M1.4** order-service: state machine (اول تست‌ها)، ایجاد سفارش idempotent، timeline، outbox
- [ ] **M1.5** payment-service: intent، mock gateway (با صفحه پرداخت ساختگی)، callback، verify job
- [ ] **M1.6** provider-engine: interface، mock provider قابل تنظیم، retry/breaker/fallback، polling
- [ ] **M1.7** اتصال Saga: رویدادها بین order ↔ payment ↔ provider + سناریوهای شکست
- [ ] **M1.8** notification-service: SMS برای پرداخت، تکمیل، شکست/بازپرداخت
- [ ] **M1.9** admin-service: داشبورد، سفارش‌ها + اکشن‌ها، کاتالوگ، نرخ ارز، providerها، RBAC، audit log
- [ ] **M1.10** E2E + داشبوردهای Grafana + `make demo`
- [ ] **M1.11** adapter درگاه پرداخت واقعی و تأمین‌کننده واقعی (بعد از نهایی شدن قرارداد و تأیید حقوقی)

**معیار پذیرش MVP:**
1. کاربر با شماره ایرانی وارد می‌شود، شماره افغانستان وارد می‌کند، اپراتور تشخیص داده می‌شود، بسته را با قیمت تومان می‌بیند، پرداخت می‌کند و ظرف ۶۰ ثانیه SMS تکمیل می‌گیرد.
2. همه هفت سناریوی شکست بخش ۴ در E2E پاس می‌شوند.
3. ادمین می‌تواند سفارش گیرکرده را retry یا refund کند و اثرش در audit log ثبت شود.
4. یک سفارش از ابتدا تا انتها با یک `correlation_id` در لاگ‌ها و trace قابل پیگیری است.
5. هیچ سرویسی به database سرویس دیگر دسترسی ندارد (تست با یوزرهای Postgres).

---

## 11. رودمپ بلندمدت (فقط برای آگاهی — پیاده‌سازی نشود)

> هدف این بخش: تصمیمات MVP طوری گرفته شوند که این مسیر بدون بازنویسی ممکن باشد.

### فاز ۲ — Financial Core
- **Ledger Service** (Go، Double-Entry): حساب‌ها برای هر ارز، سند متوازن، **بدون update/delete** (اصلاح فقط با سند معکوس)، مرجع یکتا، ثبت اتمیک. ساخت اولیه با replay رویدادهای مالی MVP.
- **Settlement Service**: سهم تأمین‌کننده، کمیسیون پلتفرم، چرخه تسویه، تطبیق با دفترکل.
- **Reconciliation**: مقایسه روزانه با گزارش درگاه و تأمین‌کننده + گزارش مغایرت.
- Refund Workflow کامل.
- ⚠️ کیف پول و تبدیل ارز فقط بعد از تأیید حقوقی و با همکاری ارائه‌دهندگان مجاز.

### فاز ۳ — Marketplace & Commerce
- Marketplace Service (Go): فروشنده، فروشگاه، پلن اشتراک، کمیسیون، امتیاز.
- Supplier Management (Django): مدارک، قرارداد، SLA، اطلاعات تسویه.
- Logistics Service (Go): مرسوله، هزینه ارسال، رهگیری، سفارش تجمیعی.
- توسعه Catalog (variants) و Pricing (هزینه ارسال، قیمت B2B).

### فاز ۴ — توسعه خدمات و B2B
- محصولات دیجیتال، Gift Card، اشتراک نرم‌افزار.
- حساب‌های تجاری، سفارش انبوه، داشبورد B2B، API عمومی برای شرکا.
- پنل تأمین‌کنندگان، سیستم تخفیف و وفاداری.
- CRM & Support (Django): تیکت، پیگیری سفارش، شکایات.
- Notification: مدیریت قالب در Django.

### فاز ۵ — مقیاس و هوشمندسازی
- انتقال سرویس‌های پرترافیک (order، payment، provider) به کلاستر Postgres مستقل.
- Kubernetes (وقتی تعداد سرویس و ترافیک توجیه کند).
- Temporal برای workflowهای پیچیده (جایگزین Saga دستی).
- gRPC برای ارتباط‌های داخلی پرتکرار.
- Analytics DB (ClickHouse) + Reporting Service از روی رویدادها (نه DB تراکنشی).
- انتخاب هوشمند تأمین‌کننده (بر اساس نرخ موفقیت، هزینه، latency).
- Disaster Recovery، بهینه‌سازی هزینه، ورود کشورها و ارزهای جدید.

### نقشه نهایی سرویس‌ها

| سرویس | زبان | فاز |
|---|---|---|
| Identity & Access (+ Profile) | Go | ۱ |
| Catalog | Go | ۱ |
| Pricing & Currency | Go | ۱ |
| Order | Go | ۱ |
| Payment | Go | ۱ |
| Provider Integration Engine | Go | ۱ |
| Notification | Go (+ قالب در Django در فاز ۴) | ۱ |
| Admin & Back Office | Django | ۱ |
| Ledger | Go | ۲ |
| Settlement | Go | ۲ |
| Marketplace | Go | ۳ |
| Supplier Management | Django | ۳ |
| Logistics | Go | ۳ |
| CRM & Support | Django | ۴ |
| Reporting & Analytics | Django + ClickHouse | ۴–۵ |

---

## 12. یادداشت حقوقی

ارائه کیف پول، نگهداری موجودی کاربران، تبدیل ارز و انتقال وجه بین ایران و افغانستان نیازمند بررسی مقررات و مجوزهای مربوط در هر دو کشور و همکاری با ارائه‌دهندگان مجاز است. انتخاب درگاه پرداخت و تأمین‌کننده خارجی نیز باید از نظر حقوقی و تحریم بررسی شود. معماری فنی به‌تنهایی مجوز انجام این فعالیت‌ها نیست.
