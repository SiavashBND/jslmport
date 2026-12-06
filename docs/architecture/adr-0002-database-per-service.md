# ADR-0002: یک database و یک یوزر Postgres برای هر سرویس

- وضعیت: پذیرفته‌شده
- تاریخ: 2026-12-06

## زمینه
سرویس‌ها باید مستقل deploy و migrate شوند و تغییر schema یک سرویس نباید سرویس دیگری را بشکند. در MVP هزینه نگهداری چند کلاستر توجیه ندارد.

## تصمیم
- **یک کلاستر PostgreSQL 16**، با **یک database جدا برای هر سرویس**:
  `identity, catalog, pricing, orders, payment, provider, notification, admin`.
- برای هر سرویس یک **login role** (`<db>_svc`) که مالک database خودش است.
- `CONNECT` روی همه databaseها (از جمله `postgres` و `template1`) از `PUBLIC` گرفته می‌شود؛ پس هیچ یوزری به database سرویس دیگر وصل نمی‌شود.
  اسکریپت: `infrastructure/docker/postgres/init/01-create-service-databases.sh`.
- ارتباط بین سرویس‌ها فقط با API رسمی یا Event. هیچ join بین databaseها وجود ندارد؛ داده لازم به‌صورت snapshot کپی می‌شود (مثل `product_snapshot` در سفارش).
- هر سرویس migrationهای خودش را با `golang-migrate` در `services/<svc>/migrations` دارد.
- ماژول profile داخل identity با schema جدای `profile` زندگی می‌کند (قابل جداسازی در آینده).

## تأیید
`make db-isolation` (اسکریپت `scripts/check_db_isolation.sh`) برای هر جفت (یوزر، database) اتصال را امتحان می‌کند: فقط database خود سرویس باید موفق باشد.

## پیامدها
- + مرز مالکیت داده صریح است؛ مهاجرت سرویس‌های پرترافیک به کلاستر جدا (فاز ۵) فقط تغییر DSN است.
- − گزارش‌گیری بین‌سرویسی از DB ممکن نیست؛ از رویدادها ساخته می‌شود (فاز ۴–۵).
- − یک کلاستر = یک نقطه خرابی مشترک در MVP؛ backup روزانه و تست بازیابی ماهانه لازم است.
