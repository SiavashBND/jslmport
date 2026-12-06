# ADR-0001: Go برای سرویس‌های هسته، Django برای پنل مدیریت

- وضعیت: پذیرفته‌شده
- تاریخ: 2026-12-06

## زمینه
هسته پلتفرم (سفارش، پرداخت، اتصال به تأمین‌کننده) باید هم‌زمانی بالا، تأخیر کم، مصرف حافظه پایین و deploy ساده داشته باشد. پنل مدیریت به CRUD سریع، فرم، RBAC و Audit نیاز دارد و تعداد کاربرانش کم است.

## تصمیم
- همه سرویس‌های هسته (identity، catalog، pricing، order، payment، provider-engine، notification) با **Go 1.26** نوشته می‌شوند:
  `chi` برای routing، `pgx/v5` (+ `sqlc`) برای Postgres، `golang-migrate`، `amqp091-go`، `slog`، OpenTelemetry. DI دستی در `main.go`.
- **admin-service** با **Django 5 + DRF + Django Admin** ساخته می‌شود و فقط از **API داخلی** سرویس‌های Go استفاده می‌کند (هرگز جداول آن‌ها را نمی‌خواند).
- کد مشترک فقط **کتابخانه‌های فنی کوچک** در `shared/go` و کلاینت‌های API در `shared/python` است؛ منطق تجاری مشترک ممنوع.

## پیامدها
- + باینری استاتیک، image کوچک distroless، startup سریع، هم‌زمانی ساده با goroutine.
- + Django Admin سرعت ساخت back office را چند برابر می‌کند.
- − دو زبان و دو toolchain در CI (golangci-lint و ruff/pytest).
- − پنل برای هر داده به API داخلی وابسته است؛ API داخلی باید پیش از صفحه پنل آماده باشد.
- نسخه Go: CLAUDE.md حداقل 1.23 را می‌خواهد؛ نسخه‌های فعلی وابستگی‌ها (OpenTelemetry، testcontainers) Go 1.26 لازم دارند، پس از 1.26 استفاده می‌کنیم.
