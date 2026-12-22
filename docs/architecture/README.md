# معماری

خلاصه: معماری microservice با database-per-service، ارتباط REST + رویداد روی RabbitMQ (topic exchange `platform.events`)، Saga ساده به‌صورت orchestration در order-service. جزئیات کامل در [CLAUDE.md](../../CLAUDE.md).

```
            ┌────────────┐
 App/Web ──►│  Gateway   │ Nginx: TLS، rate limit، X-Request-ID، مسدودسازی /internal
            └─────┬──────┘
   /api/v1/*      │                       شبکه internal
 ┌────────┬───────┼────────┬──────────┬─────────────┬───────────────┐
 identity catalog pricing  order ───► payment     provider-engine   notification
   │        │       │      │  ▲          │              │                ▲
   ▼        ▼       ▼      ▼  │ events   ▼              ▼                │
  [db]     [db]    [db]   [db]└───── RabbitMQ platform.events ◄──────────┘
                                         (outbox → relay → consumer + processed_events)
 admin-service (Django) ── فقط API داخلی (/internal/v1, service JWT)
```

## ADRها

| # | عنوان |
|---|---|
| [0001](adr-0001-go-and-django.md) | Go برای هسته، Django برای پنل |
| [0002](adr-0002-database-per-service.md) | یک database و یک یوزر Postgres برای هر سرویس |
| [0003](adr-0003-transactional-outbox.md) | Transactional Outbox و مصرف Idempotent |
| [0004](adr-0004-money-model.md) | مدل پول |
| [0005](adr-0005-observability-stack.md) | پشته Observability |
| [0006](adr-0006-authentication.md) | احراز هویت: OTP، JWT (RS256)، refresh token چرخشی |
| [0007](adr-0007-service-accounts.md) | حساب سرویس و توکن سرویس (client credentials) |
| [0008](adr-0008-account-linking.md) | آمادگی برای یکی‌شدن حساب با حساب مبتنی بر موبایل (نسخه دوم وطندار) |
| [0009](adr-0009-languages.md) | زبان‌ها: فارسی، دری، پشتو، انگلیسی |
| [0010](adr-0010-payment-verification.md) | پرداخت: تأیید فقط سمت سرور، یک پرداخت برای هر سفارش، درگاه آزمایشی |
| [0011](adr-0011-fraud-controls.md) | کنترل‌های ضدتقلب: ورود، پرداخت، سقف سفارش، فهرست مسدودی، ثبت غیرقابل‌ویرایش |
| [0012](adr-0012-provider-engine.md) | موتور تأمین‌کننده: هر سفارش فقط یک شارژ، بدون تکرار خودکار، وضعیت نامعلوم = در حال بررسی |
| [0013](adr-0013-order-saga.md) | Saga سفارش: بررسی دوم پول، توقف برای بررسی، ارسال idempotent، سقف بازپرداخت خودکار، تطبیق سه‌طرفه |
| [0014](adr-0014-notifications.md) | پیامک به خریدار به چهار زبان: فقط وقتی هنوز درست است، بدون نگه‌داری شماره و متن |
| [0015](adr-0015-admin-panel.md) | پنل مدیریت: پنج نقش با کمترین دسترسی، ورود دومرحله‌ای برای همه، چهار چشم در سرویس مالک، دفتر رویداد تغییرناپذیر |

ADR جدید: `docs/architecture/adr-NNNN-<slug>.md` با بخش‌های «زمینه / تصمیم / پیامدها».
