# ADR-0007: حساب سرویس و توکن سرویس (client credentials)

- وضعیت: پذیرفته‌شده
- تاریخ: 2026-12-08

## زمینه
order-service باید quote را در pricing-service مصرف کند (`POST /internal/v1/pricing/quotes/{id}/consume`). این مسیر داخلی است و توکن سرویس با scope `pricing:consume` لازم دارد. تا M1.3 توکن سرویس فقط با فرمان اپراتور (`server service-token`) ساخته می‌شد. سرویس در حال اجرا باید خودش توکن بگیرد.

## تصمیم
- identity-service مسیر داخلی `POST /internal/v1/auth/token` را دارد (الگوی OAuth2 client credentials). ورودی آن `client_id`، `client_secret` و در صورت نیاز `scope` است. خروجی یک JWT با `typ=service`، `sub=svc:<client_id>` و عمر ۱۰ دقیقه است.
- فهرست حساب‌های سرویس یک فایل secret است (`SERVICE_CLIENTS_FILE`). در آن **فقط SHA-256** هر secret و scopeهای مجاز ذخیره می‌شود. secretها ۳۲ بایت تصادفی‌اند، نه رمز انسانی. مقایسه در زمان ثابت انجام می‌شود. scopeی بیرون از فهرست مجاز رد می‌شود.
- هر سرویس فقط secret خودش را به‌صورت Docker secret می‌گیرد (مثلاً `order_service_client_secret`).
- در dev همه این فایل‌ها را `make certs` (`scripts/gen-dev-certs.sh`) در `infrastructure/secrets/` می‌سازد (gitignore). در prod از secret store می‌آیند.
- `shared/go/auth.ClientCredentials` توکن را کش می‌کند و بعد از گذشت ۸۰٪ عمرش توکن تازه می‌گیرد. بعد از 401 از سرویس مقابل، توکن را دور می‌اندازد و یک‌بار دوباره تلاش می‌کند.
- Gateway مسیرهای `/internal` را عبور نمی‌دهد؛ این مسیر فقط در شبکه داخلی در دسترس است.

## پیامدها
- + هیچ secret خامی در identity نیست؛ لو رفتن فایل فهرست، توکن نمی‌سازد.
- + افزودن حساب سرویس جدید (payment، provider-engine، admin) فقط یک خط در `gen-dev-certs.sh` و یک secret در compose است.
- − چرخش secret یعنی به‌روزرسانی فایل فهرست و راه‌اندازی دوباره identity. در فاز بعد می‌توان آن را به جدول DB با رابط ادمین منتقل کرد.
