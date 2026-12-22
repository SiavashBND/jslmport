# API

قراردادها **قبل از کد** نوشته می‌شوند (contract-first) و در CI با `spectral` lint می‌شوند.

- OpenAPI 3.1 هر سرویس: [`contracts/openapi/<service>.yaml`](../../contracts/openapi/)؛ اجزای مشترک (Error، Money، هدرها، پاسخ‌ها): [`components/common.yaml`](../../contracts/openapi/components/common.yaml).
- قواعد lint: [`.spectral.yaml`](../../.spectral.yaml) — `spectral:oas` + مسیرهای نسخه‌دار + propertyهای `snake_case`.
- در هر سرویس `api/` یک symlink به `contracts/openapi` است.
- رویدادها: [`contracts/events/`](../../contracts/events/README.md).

```bash
make lint-contracts
```

## قواعد

| موضوع | قاعده |
|---|---|
| مسیرها | عمومی `/api/v1/...` (از Gateway)، داخلی `/internal/v1/...` (فقط شبکه داخلی؛ Gateway آن را 404 می‌دهد) |
| بدنه | JSON با `snake_case`؛ فیلد ناشناخته ← 400 |
| زمان | ISO-8601، UTC |
| پول | `{"amount": 1250000, "currency": "IRR"}` — عدد صحیح، [ADR-0004](../architecture/adr-0004-money-model.md) |
| صفحه‌بندی | cursor-based: `?cursor=&limit=` (حداکثر ۱۰۰)، پاسخ `next_cursor` |
| Idempotency | هدر `Idempotency-Key` برای ایجاد سفارش، ایجاد/تأیید پرداخت، ارسال به provider. تکرار با همان بدنه ← همان پاسخ (+`Idempotency-Replayed: true`)؛ بدنه متفاوت ← 409 |
| ردیابی | `X-Request-ID`، `X-Correlation-ID`، `traceparent` در همه درخواست‌ها و رویدادها |
| سلامت | `GET /healthz`، `GET /readyz` (DB + broker)، `GET /metrics` |
| احراز هویت | کاربر: Bearer JWT (RS256)؛ سرویس‌به‌سرویس و پنل: service JWT |

## مدل خطا

```json
{ "error": { "code": "QUOTE_EXPIRED", "message": "…", "details": {}, "request_id": "…" } }
```

| HTTP | کاربرد | کدهای عمومی |
|---|---|---|
| 400 | اعتبارسنجی | `VALIDATION_ERROR` |
| 401 | توکن نامعتبر | `UNAUTHORIZED` |
| 403 | دسترسی | `FORBIDDEN` |
| 404 | یافت نشد | `NOT_FOUND` |
| 409 | تعارض / انتقال نامعتبر / idempotency | `CONFLICT`, `INVALID_TRANSITION`, `IDEMPOTENCY_KEY_MISMATCH`, `IDEMPOTENCY_REQUEST_IN_PROGRESS` |
| 422 | قاعده کسب‌وکار | کد دامنه، مثل `QUOTE_EXPIRED`, `OTP_INVALID`, `OPERATOR_NOT_DETECTED` |
| 429 | محدودیت نرخ | `RATE_LIMITED` |
| 5xx | خطای داخلی (علت هرگز به کلاینت داده نمی‌شود) | `INTERNAL_ERROR`, `SERVICE_UNAVAILABLE` |

پیاده‌سازی Go: `shared/go/apperr`. Django باید همین شکل را برگرداند.

## identity-service (M1.1)

قرارداد: [`identity-service.yaml`](../../contracts/openapi/identity-service.yaml)، طراحی: [ADR-0006](../architecture/adr-0006-authentication.md).

```bash
# ۱) درخواست کد (۲۰۲؛ ارسال مجدد بعد از ۶۰ ثانیه)
curl -X POST localhost:8080/api/v1/auth/otp/request -d '{"phone":"09121234567"}'
# ۲) در dev کد از صندوق mock SMS خوانده می‌شود (فقط پورت داخلی سرویس، نه Gateway)
curl -G localhost:8101/internal/v1/dev/sms/last --data-urlencode phone=+989121234567
# ۳) ورود/ثبت‌نام
curl -X POST localhost:8080/api/v1/auth/otp/verify \
  -d '{"phone":"+989121234567","code":"123456","device":{"device_id":"d1","platform":"android"}}'
```

| کد خطا | HTTP | معنی |
|---|---|---|
| `OTP_INVALID` | 422 | کد اشتباه (`details.attempts_left`) |
| `OTP_EXPIRED` | 422 | کدی وجود ندارد یا منقضی شده |
| `OTP_ATTEMPTS_EXCEEDED` | 422 | ۵ تلاش ناموفق؛ کد باطل شد |
| `COUNTRY_NOT_SUPPORTED` | 422 | شماره خارج از ایران/افغانستان |
| `RATE_LIMITED` | 429 | با هدر `Retry-After` و `details.retry_after` |
| `USER_BLOCKED` | 403 | کاربر مسدود است |
| `LOGIN_TEMPORARILY_LOCKED` | 429 | ۱۰ کد اشتباه در یک ساعت: شماره و دستگاه ۳۰ دقیقه قفل‌اند، حتی با کد درست ([ADR-0011](../architecture/adr-0011-fraud-controls.md)) |
| `REGISTRATION_LIMITED` | 429 | سقف ساخت حساب تازه برای این IP یا دستگاه در روز پر شده |

اپ باید در `otp/request` و `otp/verify` شناسه پایدار دستگاه (`device_id`) را بفرستد. سقف درخواست کد و قفل ورود برای هر دستگاه هم جدا حساب می‌شود.
| `INVALID_REFRESH_TOKEN` / `REFRESH_TOKEN_REUSED` | 401 | توکن نامعتبر / استفاده مجدد (session باطل شد) |

## catalog-service (M1.2)

قرارداد: [`catalog-service.yaml`](../../contracts/openapi/catalog-service.yaml).

```bash
curl -G localhost:8080/api/v1/catalog/operators/detect --data-urlencode msisdn=0791234567   # -> ROSHAN
curl "localhost:8080/api/v1/catalog/products?operator=ROSHAN&type=data_bundle&limit=20"     # ارزان به گران، cursor-based
```

- شماره گیرنده در هر قالب رایج پذیرفته می‌شود (`+9379…`، `0093…`، `079…`، ارقام فارسی). شماره غیرافغانستانی ← 400، پیش‌شماره ناشناخته ← 422 `OPERATOR_NOT_DETECTED`.
- `/internal/v1/catalog/*` فقط با **توکن سرویس** (`typ=service`): خواندن با scope `catalog:read`، نوشتن با `catalog:write`؛ scope `admin` هر دو را دارد. کد تکراری ← 409، انتقال وضعیت نامجاز ← 409 `INVALID_TRANSITION`، اپراتور/دسته ناموجود ← 422.
- توکن سرویس برای اسکریپت‌ها و seed با دستور اپراتوری صادر می‌شود:
  `docker compose … exec identity-service /server service-token -sub NAME -scope catalog:write -ttl 10m`
  سرویس‌ها خودشان با `POST /internal/v1/auth/token` (client credentials) توکن می‌گیرند ([ADR-0007](../architecture/adr-0007-service-accounts.md)).
- نام‌ها: `name_fa`، `name_prs` و `name_en` اجباری‌اند. `name_ps` (پشتو) تا پایان بازبینی اختیاری است؛ اگر خالی بود، اپ نام دری را نشان می‌دهد ([ADR-0009](../architecture/adr-0009-languages.md)).

## pricing-service (M1.3)

قرارداد: [`pricing-service.yaml`](../../contracts/openapi/pricing-service.yaml).

```bash
curl localhost:8080/api/v1/pricing/rates
curl -X POST localhost:8080/api/v1/pricing/quote -H "Authorization: Bearer $ACCESS" \
  -H 'content-type: application/json' -d '{"product_id":"…","pay_currency":"IRR"}'
```

- Quote فقط برای کاربر واردشده (access token)، ۱۰ دقیقه معتبر، با `breakdown` کامل (قیمت پایه، نرخ + منبع، حاشیه، کارمزد، تخفیف، گرد کردن، جمع).
- `POST /internal/v1/pricing/quotes/{id}/consume` با scope `pricing:consume` (order-service): idempotent روی `order_id` — همان سفارش دوباره ← 200 با همان quote؛ سفارش دیگر ← 409 `QUOTE_ALREADY_CONSUMED`؛ منقضی ← 422 `QUOTE_EXPIRED`؛ کاربر دیگر ← 422 `QUOTE_USER_MISMATCH`.
- ثبت نرخ و قانون با scope `pricing:write` (یا `admin`)؛ نرخ بدون منبع یا بازه اعتبار ← 400.

| کد خطا | HTTP | معنی |
|---|---|---|
| `PRODUCT_UNAVAILABLE` | 422 | محصول وجود ندارد یا منتشر نشده |
| `FX_RATE_UNAVAILABLE` | 422 | نرخ معتبری برای این جفت ارز ثبت نشده |
| `PAY_CURRENCY_NOT_SUPPORTED` | 422 | در MVP فقط `IRR` |
| `PRICING_RULE_INVALID` | 422 | قانون قیمت قابل اعمال نیست (مثلاً ارز کارمزد ≠ ارز پرداخت) |
| `CATALOG_UNAVAILABLE` | 503 | catalog در دسترس نیست؛ دوباره تلاش کنید |

## order-service (M1.4)

قرارداد: [`order-service.yaml`](../../contracts/openapi/order-service.yaml). وضعیت‌ها و انتقال‌ها: `services/order-service/internal/domain/order_state.go` (تنها مرجع).

```bash
curl -X POST localhost:8080/api/v1/orders -H "Authorization: Bearer $ACCESS" -H "Idempotency-Key: $(uuidgen)" \
  -H 'content-type: application/json' -d '{"quote_id":"…","recipient_msisdn":"+93791234567"}'
curl localhost:8080/api/v1/orders/$ID/timeline -H "Authorization: Bearer $ACCESS"
```

- `POST /api/v1/orders` هدر `Idempotency-Key` را لازم دارد. همان کلید با همان بدنه ← همان سفارش (`Idempotency-Replayed: true`)؛ همان کلید با بدنه دیگر ← 409.
- شناسه سفارش از (کاربر، کلید) ساخته می‌شود. اگر quote مصرف شده ولی پاسخ pricing گم شده باشد، تکرار درخواست همان مصرف را replay می‌کند و سفارش دوم ساخته نمی‌شود.
- گیرنده باید موبایل افغانستان باشد و اپراتورش (تشخیص catalog) همان اپراتور بسته باشد.
- قیمت و محصول هنگام ثبت snapshot می‌شوند و تغییر نرخ ارز آن‌ها را عوض نمی‌کند.
- لغو فقط در `Created` و `AwaitingPayment`. سفارش پرداخت‌نشده بعد از ۳۰ دقیقه خودکار لغو می‌شود.
- هر انتقال در یک تراکنش: به‌روزرسانی سفارش (با `version`) + ردیف تاریخچه + رویداد در outbox. همه رویدادهای یک سفارش یک `correlation_id` دارند.
- داخلی (توکن سرویس): فهرست/جزئیات/timeline با `orders:read`؛ لغو ادمین با `orders:write`؛ `retry` (SupplierFailed → Processing و سپس retry در provider-engine با **توکن خودِ مدیر**) و `refund` (درخواست دو نفره) فقط با `admin` و `Idempotency-Key`. `?stuck=true`: سفارش‌های منتظر یک شخص (`SupplierFailed`، متوقف، شارژ در حال بررسی) یا `Paid`/`Processing`/`RefundPending` بیش از `STUCK_AFTER`. `?held=true`: فقط سفارش‌های متوقف.
- `POST /api/v1/orders/{id}/pay` (با `Idempotency-Key`) پرداخت سفارش را در payment-service باز می‌کند، سفارش را به `AwaitingPayment` می‌برد و `{payment_id, redirect_url}` برمی‌گرداند. تکرار آن همان پرداخت را برمی‌گرداند. اگر پرداخت قبلاً بسته شده باشد: 422 `PAYMENT_CLOSED`.

| کد خطا | HTTP | معنی |
|---|---|---|
| `QUOTE_NOT_FOUND` | 422 | quote وجود ندارد یا مال کاربر دیگری است |
| `QUOTE_EXPIRED` | 422 | quote منقضی شده؛ قیمت تازه بگیرید |
| `QUOTE_ALREADY_CONSUMED` | 409 | این quote برای سفارش دیگری مصرف شده |
| `OPERATOR_NOT_DETECTED` | 422 | پیش‌شماره گیرنده به هیچ اپراتور فعالی نمی‌خورد |
| `MSISDN_OPERATOR_MISMATCH` | 422 | شماره مال اپراتور دیگری است (`details.detected_operator`) |
| `INVALID_TRANSITION` | 409 | انتقال وضعیت مجاز نیست (`details.from`, `details.to`) |
| `CONCURRENT_MODIFICATION` | 409 | سفارش هم‌زمان تغییر کرد؛ دوباره تلاش کنید |
| `PAYMENT_NOT_FOUND` | 422 | بازپرداخت سفارشی که پرداخت ندارد |
| `PRICING_UNAVAILABLE` / `CATALOG_UNAVAILABLE` / `PAYMENT_UNAVAILABLE` | 503 | سرویس مقابل در دسترس نیست؛ کلید آزاد می‌شود و می‌توان دوباره تلاش کرد |
| `PAYMENT_CLOSED` | 422 | پرداخت این سفارش قبلاً بسته شده (موفق، ناموفق یا منقضی) |
| `DAILY_LIMIT_REACHED` | 422 | سقف ۲۴ ساعته کاربر (تعداد یا مبلغ) یا شماره مقصد پر شده (`details.limit`: `user_orders` / `user_amount` / `recipient_orders`؛ `details.max`: سقفِ در حال اجرا — تعداد، یا تومان برای مبلغ) |
| `ORDER_RATE_LIMITED` | 429 | سفارش‌های پشت‌سرهم (۳ در ۵ دقیقه) |
| `ORDER_REFUSED` | 403 | عمداً مبهم: فهرست مسدودی یا چند حساب برای یک مقصد (جزئیات فقط در `risk_events`) |

**ضدتقلب و اکشن‌های مدیر** ([ADR-0011](../architecture/adr-0011-fraud-controls.md)). همه این مسیرها داخلی‌اند و scope `admin` می‌خواهند. IP مدیر در هدر `X-Admin-IP` می‌آید (پنل آن را می‌گذارد).
- بازپرداخت دو نفره:
  - `POST /internal/v1/orders/{id}/refund` درخواست مدیر اول است (202).
  - `POST …/refund/approve` یا `…/refund/reject` تصمیم مدیر **دیگر** است. همان مدیر ← 409.
- فهرست مسدودی:
  - `GET|POST /internal/v1/risk/blocks` و `POST /internal/v1/risk/blocks/unblock` (`kind`: `user` | `msisdn`، با دلیل)
  - `GET /internal/v1/risk/events`: رد شدن‌ها و تعارض‌های پرداخت
- ثبت اکشن‌های مدیر: `GET /internal/v1/audit` (فقط افزودنی، زنجیره هش) و `GET /internal/v1/audit/verify` (`{ok, checked, problem?}`).
- `admin_id` حداکثر ۱۰۰ نویسه است و مقدار `system` (رزرو برای خود سیستم) در هیچ اکشنی پذیرفته نمی‌شود.

**Saga (M1.7)** ([ADR-0013](../architecture/adr-0013-order-saga.md)):
- سفارش‌ها با رویدادها جلو می‌روند:
  - `PaymentSucceeded` ← `Paid` ← dispatcher ← `Processing` ← `SupplierOrderSucceeded` ← `Completed`
  - `SupplierOrderFailed` ← `SupplierFailed` ← سیاست بازپرداخت
  - `RefundCompleted` ← `Refunded`
- پاسخ سفارش دو فیلد تازه دارد:
  - `under_review` (برای کاربر هم): سفارش متوقف است یا نتیجه شارژ هنوز قطعی نیست.
  - `review` (فقط API داخلی): `held_reason`، `supplier_review`، `dispatch_attempts`، `dispatch_error`، `retry_pending`، `retry_count`.
- **بازپرداخت بعد از شکست قطعی:** تا `AUTO_REFUND_MAX_TOMAN` خودکار انجام می‌شود (audit `refund.automatic`). بالاتر از آن یک درخواست با `requested_by=system` ساخته می‌شود (audit `refund.requested`) که یک مدیر تأیید یا رد می‌کند.
- **تطبیق سه‌طرفه:** `GET /internal/v1/orders-reconciliation/runs`، `GET …/runs/{run}/mismatches` (`orders:read` یا `admin`) و `POST …/run` (`admin`، `{from, to, admin_id}`).

| کد خطا | HTTP | معنی |
|---|---|---|
| `ORDER_HELD_FOR_REVIEW` | 409 | سفارش متوقف است (پرداخت یا شارژ با سفارش نمی‌خواند)؛ هیچ اکشنی تا حل آن |
| `REFUND_APPROVAL_PENDING` | 409 | درخواست بازپرداخت باز است؛ قبل از retry آن را رد کنید |
| `RETRY_NOT_CONFIRMED` | 503 | provider-engine پاسخ نداد؛ سفارش در `Processing` با `retry_pending` است؛ دوباره retry کنید (همان کلید، هرگز دو شارژ) |

## payment-service (M1.5)

قرارداد: [`payment-service.yaml`](../../contracts/openapi/payment-service.yaml). تصمیم‌ها: [ADR-0010](../architecture/adr-0010-payment-verification.md).

مسیر کاربر: `POST /api/v1/orders/{id}/pay` ← `redirect_url` (صفحه بانک) ← بانک مرورگر را به `/api/v1/payments/callbacks/{gateway}` برمی‌گرداند ← verify سمت سرور ← redirect به `return_url` اپ با `payment_id`، `order_id` و `payment_status` (`succeeded` | `failed` | `expired` | `pending`؛ فقط برای نمایش).

- **عمومی (از Gateway):**
  - `GET|POST /api/v1/payments/callbacks/{gateway}`: callback بانک. همان‌طور که رسیده ذخیره می‌شود، امضا و IP بررسی می‌شود، و بعد verify انجام می‌شود. callback تکراری اثر دوم ندارد.
  - `/api/v1/payments/mock-gateway/{authority}`: صفحه بانک آزمایشی؛ فقط وقتی `MOCK_GATEWAY_ENABLED` روشن باشد (هرگز در prod).
- **داخلی (توکن سرویس):**
  - `POST /internal/v1/payments/intents` با `payments:write` و `Idempotency-Key`. برای هر سفارش فقط یک پرداخت ساخته می‌شود؛ درخواست دوباره همان را برمی‌گرداند (200).
  - `GET /internal/v1/payments/{id}`: پرداخت به‌همراه بازپرداخت‌هایش.
  - `POST /internal/v1/payments/{id}/refund` با `payments:refund` یا `admin` و `Idempotency-Key`. این کلید مرجع بازپرداخت است.
- مبلغ فقط IRR است. مهلت پرداخت ۲۰ دقیقه است (`PAYMENT_TTL`، کمتر از لغو ۳۰ دقیقه‌ای سفارش). job verify هر دقیقه پرداخت‌هایی را که ۱۵ دقیقه بی‌خبر مانده‌اند بررسی می‌کند.
- رویدادها: `PaymentSucceeded`، `PaymentFailed` (`reason`: `declined` / `cancelled_by_user` / `verify_failed` / `expired`)، `RefundCompleted`. همه با `correlation_id` همان سفارش منتشر می‌شوند و order-service آن‌ها را مصرف می‌کند (M1.7).
- **بازپرداخت از رویداد (M1.7):** `RefundRequested` (فقط از order-service) در همان تراکنش رویداد در صف `refunds` قرار می‌گیرد و worker آن را با مرجع `refund_ref` به بانک می‌فرستد. اگر بانک در دسترس نباشد، دوباره تلاش می‌کند: ۱ دقیقه، دوبرابرشونده تا ۱ ساعت. درخواست نادرست رد و هشدار داده می‌شود: پرداخت، کاربر یا ارز دیگر، یا بیش از مبلغ.
- **تطبیق بانک (M1.7)، فقط‌خواندنی و شبانه با `Inquire` درگاه:**
  - `GET /internal/v1/payments?created_from&created_to` (`payments:read`)
  - `GET /internal/v1/payments/reconciliation/runs`، `…/runs/{run}/mismatches`
  - `POST …/reconciliation/run` (`admin`)

| کد خطا | HTTP | معنی |
|---|---|---|
| `PAYMENT_INTENT_MISMATCH` | 409 | سفارش قبلاً پرداختی با مبلغ، کاربر یا درگاه دیگر دارد |
| `UNKNOWN_GATEWAY` | 422 | درگاه ناشناخته |
| `PAYMENT_CLOSED` | 422 | مهلت پرداخت تمام شده |
| `PAYMENT_GATEWAY_UNAVAILABLE` | 503 | بانک جلسه را باز نکرد یا به بازپرداخت جواب نداد؛ با همان کلید دوباره تلاش کنید |
| `INVALID_CALLBACK_SIGNATURE` / `CALLBACK_IP_NOT_ALLOWED` | 403 | callback جعلی یا از مبدأ غیرمجاز (در `gateway_callbacks` ذخیره می‌شود) |
| `PAYMENT_NOT_REFUNDABLE` | 422 | فقط پرداخت تأییدشده قابل بازپرداخت است |
| `REFUND_EXCEEDS_PAYMENT` | 422 | مبلغ بازپرداخت از باقی‌مانده پرداخت بیشتر است |

**نگه‌داشتن برای بررسی** ([ADR-0011](../architecture/adr-0011-fraud-controls.md)): در این حالت‌ها پرداخت `needs_review` می‌شود و `review_reason` و `paid_amount` می‌گیرد:
- بانک «پرداخت شد» بگوید ولی مبلغ نگوید (`amount_not_confirmed`)
- مبلغ با مبلغ قفل‌شده فرق کند (`amount_mismatch`)
- شماره پیگیری بانک قبلاً برای پرداخت دیگری استفاده شده باشد (`reference_reused`)

در این حالت نه رویداد موفق منتشر می‌شود و نه ناموفق. کاربر به اپ با `payment_status=review` برمی‌گردد.

## provider-engine (M1.6)

قرارداد: [`provider-engine.yaml`](../../contracts/openapi/provider-engine.yaml). تصمیم‌ها: [ADR-0012](../architecture/adr-0012-provider-engine.md).

- **داخلی:**
  - `POST /internal/v1/providers/orders`:
    - scope `providers:write` و `Idempotency-Key`. برای هر سفارش فقط یک بار پذیرفته می‌شود (202). تکرار با همان جزئیات ← 200 همان، با جزئیات دیگر ← 409.
    - مبلغ و اپراتور با catalog مقایسه می‌شوند.
    - ارسال به تأمین‌کننده را dispatcher انجام می‌دهد و نتیجه با رویدادهای `SupplierOrderSucceeded` و `SupplierOrderFailed` اعلام می‌شود.
  - `GET /internal/v1/providers/orders/{id}`: سفارش با همه تلاش‌ها. شماره مقصد برگردانده نمی‌شود.
  - `POST …/orders/{id}/retry` (`admin`، با `admin_id` و `reason`): فقط بعد از شکست قطعی همه تلاش‌ها. تأمین‌کننده‌ای را ترجیح می‌دهد که امتحان نشده است.
  - `POST …/orders/{id}/recheck` (`admin`): استعلام فوری وضعیت. هرگز ارسال یا بازپرداخت نمی‌کند.
  - `GET /internal/v1/providers/health`، `GET /internal/v1/providers/{provider}/products`
  - تطبیق:
    - `GET /internal/v1/providers/reconciliation/runs`
    - `GET …/runs/{id}/mismatches`
    - `POST …/reconciliation/run` (`admin`، بازه حداکثر ۳۱ روز)
- **عمومی:** `POST /api/v1/providers/{provider}/callbacks`. امضای HMAC و IP بررسی می‌شود. callback فقط استعلام را جلو می‌اندازد.
- `GET /internal/v1/providers/orders?created_from&created_to` (`providers:read`): فهرست برای تطبیق سه‌طرفه، بدون شماره مقصد (M1.7).
- رویداد `SupplierOrderUnderReview` (M1.7): وقتی نتیجه نامعلوم یا نیازمند بررسی می‌شود منتشر می‌شود، تا order-service سفارش را «در حال بررسی» نشان دهد.
- **وضعیت سفارش:** `accepted` ← `processing` / `unknown` ← `succeeded` / `failed` / `needs_review`.
  - `unknown` یعنی در حال بررسی: نه ارسال دوباره، نه retry، نه بازپرداخت.

| کد خطا | HTTP | معنی |
|---|---|---|
| `SUPPLIER_ORDER_MISMATCH` | 409 | این سفارش قبلاً با شماره، محصول یا مبلغ دیگری ثبت شده |
| `FACE_VALUE_MISMATCH` | 422 | مبلغ با catalog نمی‌خواند (دست‌کاری یا داده کهنه) |
| `OPERATOR_MISMATCH` | 422 | شماره مال اپراتور محصول نیست |
| `PRODUCT_NOT_FOUND` / `PRODUCT_UNAVAILABLE` | 422 | محصول نیست یا منتشر نشده |
| `NO_PROVIDER_AVAILABLE` | 422 | هیچ تأمین‌کننده سالم و فعالی برای محصول نیست؛ چیزی ارسال نشد |
| `SUPPLIER_ORDER_NOT_RETRYABLE` | 409 | تلاشی هنوز باز، نامعلوم، در بررسی یا موفق است |
| `INVALID_CALLBACK_SIGNATURE` / `CALLBACK_IP_NOT_ALLOWED` | 403 | callback جعلی یا از مبدأ غیرمجاز (ذخیره می‌شود) |

**تأمین‌کننده آزمایشی** (`mock`، `mock2`؛ هرگز در prod): چهار رقم آخر شماره سناریو را تعیین می‌کند.

| آخر شماره | رفتار `mock` |
|---|---|
| `0001` | رد فوری `OPERATOR_UNAVAILABLE` |
| `0002` | انجام شد، پاسخ گم شد ← بعد از استعلام: موفق |
| `0003` | انجام نشد، پاسخ گم شد ← بعد از استعلام: ناموفق |
| `0004` | در حال انجام، ۲۰ ثانیه بعد موفق |
| `0005` | برای همیشه در حال انجام (ارجاع بعد از ۱۲ ساعت) |
| `0006` | شارژ با مبلغ دیگر ← `needs_review` |
| `0007` | هرگز نرسید ← «پیدا نشد» ← شکست پس از ۳ پاسخ و ۱۰ دقیقه |
| `0008` | `INVALID_MSISDN` |
| بقیه | موفق فوری |

`mock2` همه را موفق انجام می‌دهد، به جز `0008`.

## identity — توکن سرویس (M1.4)

`POST /internal/v1/auth/token` با `{client_id, client_secret, scope?}` ← توکن سرویس ۱۰ دقیقه‌ای. فقط شبکه داخلی ([ADR-0007](../architecture/adr-0007-service-accounts.md)).

## identity — اطلاعات تماس برای پیامک (M1.8)

`GET /internal/v1/users/{id}/contact` ← `{user_id, phone, language, sms_enabled, status}`.
- فقط توکن سرویس با scope `users:contact`. فقط notification-service این scope را دارد. order-service ← 403، توکن کاربر ← 401/403.
- `Cache-Control: no-store`.

## notification-service (M1.8)

پیامک خریدار از روی رویدادها، به زبان خریدار ([ADR-0014](../architecture/adr-0014-notifications.md)). API عمومی ندارد.

| مسیر | دسترسی | توضیح |
|---|---|---|
| `GET /internal/v1/notifications?order_id=` یا `?user_id=` | scope `notifications:read` یا `admin` | فهرست پیامک‌ها، با وضعیت (`pending`/`sent`/`skipped`/`failed`)، دلیل رد، زبان و تعداد پیامک. **بدون شماره و متن**. `limit` بین ۱ و ۱۰۰ و cursor |
| `GET /internal/v1/dev/sms?phone=` | `admin`، فقط با ارائه‌دهنده آزمایشی | صندوق پیامک‌های آزمایشی (برای دمو و smoke) |

## مسیرهای تازه برای پنل (M1.9)

همه با توکن سرویس پنل (scope `admin`)؛ اقدام‌ها `admin_id` در بدنه و `X-Admin-IP` در هدر دارند.

| سرویس | مسیر | توضیح |
|---|---|---|
| order | `POST /internal/v1/orders/{id}/hold/release` و `/approve` و `/reject` | آزادسازی دونفره سفارش نگه‌داشته؛ `Idempotency-Key`؛ تأییدکننده ≠ درخواست‌کننده (403 `SAME_ADMIN_NOT_ALLOWED`)؛ سفارش نگه‌داشته‌نشده ← 422 `ORDER_NOT_HELD` |
| order | `POST /internal/v1/orders/{id}/refund` و `/refund/approve` روی سفارش نگه‌داشته با `payment_needs_review` | بازگرداندن دونفره **مبلغی که بانک برداشته**؛ سفارش ← PaymentFailed؛ آزادسازی ساده ← 422 `HOLD_NEEDS_REFUND`؛ مبلغ برداشت‌شده نامعلوم ← 422 `PAID_AMOUNT_UNKNOWN`؛ payment-service در دسترس نیست ← 503 ([ADR-0016](../architecture/adr-0016-e2e-held-payment-observability.md)) |
| order | `GET /internal/v1/approvals?status=&kind=&order_id=` | صف درخواست‌های دونفره |
| order | `GET /internal/v1/orders-stats?since=` | اعداد داشبورد (بر اساس وضعیت، نگه‌داشته، گیرکرده، درخواست باز) |
| order | `GET /internal/v1/orders?order_no=` | جستجو با شماره کامل یا کد کوتاه پیامک (`123`، `#123`) |
| pricing | `POST/GET /internal/v1/pricing/changes`، `GET /{id}`، `POST /{id}/approve` و `/reject` | تغییر دستی نرخ یا قانون قیمت، دونفره. اختلاف بیش از ۲٪ با بن‌بست ← `flagged` و هشدار |
| pricing | `POST /internal/v1/pricing/rates` و `/rules` | اکنون فقط `pricing:write` (seed و فید خودکار)؛ پنل از این راه نمی‌نویسد |
| payment | `POST /internal/v1/payments/{id}/refund` | فقط `payments:refund` (order-service)؛ scope پنل رد می‌شود |
| identity | `GET /internal/v1/users?phone=` و `/users/{id}` | فهرست و جزئیات کاربر برای پنل، فقط خواندنی، `no-store` |

## پنل مدیریت (Django، پورت 8000)

صفحه‌های HTML، نه API عمومی. `GET /healthz` برای سلامت. جدول نقش‌ها در [ADR-0015](../architecture/adr-0015-admin-panel.md).

## پورت‌ها (dev)

| سرویس | پورت |
|---|---|
| Gateway | 8080 (HTTP)، 8443 (TLS) |
| hello-service (فاز ۰) | 8100 |
| identity / catalog / pricing / order / payment / provider-engine / notification | 8101 … 8107 |
| Admin (Django) | 8000 |
