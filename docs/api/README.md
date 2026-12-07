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
| `INVALID_REFRESH_TOKEN` / `REFRESH_TOKEN_REUSED` | 401 | توکن نامعتبر / استفاده مجدد (session باطل شد) |

## catalog-service (M1.2)

قرارداد: [`catalog-service.yaml`](../../contracts/openapi/catalog-service.yaml).

```bash
curl -G localhost:8080/api/v1/catalog/operators/detect --data-urlencode msisdn=0791234567   # -> ROSHAN
curl "localhost:8080/api/v1/catalog/products?operator=ROSHAN&type=data_bundle&limit=20"     # ارزان به گران، cursor-based
```

- شماره گیرنده در هر قالب رایج پذیرفته می‌شود (`+9379…`، `0093…`، `079…`، ارقام فارسی). شماره غیرافغانستانی ← 400، پیش‌شماره ناشناخته ← 422 `OPERATOR_NOT_DETECTED`.
- `/internal/v1/catalog/*` فقط با **توکن سرویس** (`typ=service`): خواندن با scope `catalog:read`، نوشتن با `catalog:write`؛ scope `admin` هر دو را دارد. کد تکراری ← 409، انتقال وضعیت نامجاز ← 409 `INVALID_TRANSITION`، اپراتور/دسته ناموجود ← 422.
- توکن سرویس تا M1.9 فقط با دستور اپراتوری صادر می‌شود:
  `docker compose … exec identity-service /server service-token -sub NAME -scope catalog:write -ttl 10m`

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

## پورت‌ها (dev)

| سرویس | پورت |
|---|---|
| Gateway | 8080 (HTTP)، 8443 (TLS) |
| hello-service (فاز ۰) | 8100 |
| identity / catalog / pricing / order / payment / provider-engine / notification | 8101 … 8107 |
| Admin (Django) | 8000 |
