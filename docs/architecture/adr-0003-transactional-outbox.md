# ADR-0003: انتشار رویداد با Transactional Outbox و مصرف Idempotent

- وضعیت: پذیرفته‌شده
- تاریخ: 2026-12-06

## زمینه
تغییر وضعیت (مثلاً سفارش ← Paid) و انتشار رویداد باید یا هر دو رخ دهند یا هیچ‌کدام. نوشتن در DB و سپس publish مستقیم به RabbitMQ در صورت crash بین دو مرحله رویداد را گم می‌کند یا رویداد بدون تغییر وضعیت می‌فرستد.

## تصمیم
**تولید (shared/go/outbox):**
- رویداد در جدول `outbox` همان سرویس و در **همان تراکنش** تغییر وضعیت درج می‌شود (`outbox.Insert(ctx, tx, routingKey, envelope)`).
- یک goroutine (`outbox.Relay`) هر ۵۰۰ms ردیف‌های منتشرنشده را با
  `SELECT … ORDER BY created_at FOR UPDATE SKIP LOCKED LIMIT n` می‌خواند، با **publisher confirms** روی exchange `platform.events` منتشر و `published_at` را ثبت می‌کند.
- در خطای publish، اجرا متوقف می‌شود (حفظ ترتیب) و `attempts`/`last_error` ثبت می‌شود. متریک `outbox_pending` منتشر می‌شود.
- چند replica می‌توانند relay اجرا کنند (SKIP LOCKED).

**مصرف (shared/go/rabbitmq):**
- تحویل at-least-once است؛ پس هر مصرف‌کننده در یک تراکنش ابتدا `INSERT INTO processed_events (event_id) ON CONFLICT DO NOTHING` می‌کند؛ اگر ردیفی درج نشد، رویداد تکراری است و فقط ack می‌شود. handler در **همان تراکنش** اجرا می‌شود.
- هر صف `<q>.retry` (TTL و dead-letter به صف اصلی) و `<q>.dlq` دارد. خطای گذرا تا ۳ بار با تأخیر retry می‌شود؛ `PermanentError` یا اتمام retry ← DLQ. کپی به retry/DLQ با confirm انجام و سپس پیام اصلی ack می‌شود.
- `trace_parent` و `correlation_id` از envelope به context مصرف‌کننده منتقل می‌شوند.

## پیامدها
- + هیچ رویدادی گم نمی‌شود و اثر دوم نمی‌گذارد. تست Integration (`shared/go/rabbitmq/integration_test.go`) تکرار، retry و DLQ را با RabbitMQ و Postgres واقعی پوشش می‌دهد.
- − تأخیر انتشار تا ~۵۰۰ms. ترتیب فقط در سطح هر سرویس تولیدکننده حفظ می‌شود؛ مصرف‌کننده‌ها نباید به ترتیب سراسری تکیه کنند (state machine سفارش انتقال‌های نامعتبر را رد می‌کند).
- − جدول outbox رشد می‌کند؛ پاک‌سازی ردیف‌های منتشرشده قدیمی‌تر از ۷ روز در هر سرویس لازم است. (ردیف‌های رویدادهای مالی تا ساخت Ledger در فاز ۲ نگه داشته می‌شوند تا replay ممکن باشد.)
