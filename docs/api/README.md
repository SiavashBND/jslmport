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

## پورت‌ها (dev)

| سرویس | پورت |
|---|---|
| Gateway | 8080 (HTTP)، 8443 (TLS) |
| hello-service (فاز ۰) | 8100 |
| identity / catalog / pricing / order / payment / provider-engine / notification | 8101 … 8107 |
| Admin (Django) | 8000 |
