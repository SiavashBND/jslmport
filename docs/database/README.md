# Database

[ADR-0002](../architecture/adr-0002-database-per-service.md): یک کلاستر PostgreSQL 16، یک database و یک یوزر برای هر سرویس.

| سرویس | database | یوزر | متغیر رمز در `.env` |
|---|---|---|---|
| identity-service | `identity` | `identity_svc` | `IDENTITY_DB_PASSWORD` |
| catalog-service | `catalog` | `catalog_svc` | `CATALOG_DB_PASSWORD` |
| pricing-service | `pricing` | `pricing_svc` | `PRICING_DB_PASSWORD` |
| order-service | `orders` | `orders_svc` | `ORDERS_DB_PASSWORD` |
| payment-service | `payment` | `payment_svc` | `PAYMENT_DB_PASSWORD` |
| provider-engine | `provider` | `provider_svc` | `PROVIDER_DB_PASSWORD` |
| notification-service | `notification` | `notification_svc` | `NOTIFICATION_DB_PASSWORD` |
| admin-service | `admin` | `admin_svc` | `ADMIN_DB_PASSWORD` |

بررسی ایزوله بودن: `make db-isolation`.

## Migration

- ابزار: `golang-migrate`؛ فایل‌ها: `services/<svc>/migrations/NNNN_name.up.sql` و `.down.sql`.
- هر سرویس فقط با یوزر خودش migrate می‌کند؛ `make migrate` همه را به ترتیب اجرا می‌کند.
- migration باید backward-compatible باشد (expand → migrate → contract) تا deploy بدون downtime ممکن باشد.

## جداول استاندارد

هر سرویسی که رویداد منتشر/مصرف می‌کند یا API idempotent دارد این جداول را در migration خودش کپی می‌کند (DDL مرجع در کد):

| جدول | منبع DDL | کاربرد |
|---|---|---|
| `outbox` | `outbox.Schema` | رویدادهای منتشرنشده ([ADR-0003](../architecture/adr-0003-transactional-outbox.md)) |
| `processed_events` | `rabbitmq.ProcessedEventsSchema` | حذف تکرار در مصرف‌کننده |
| `idempotency_keys` | `idempotency.PostgresSchema` | ذخیره پاسخ درخواست‌های idempotent (+ کش Redis) |

## identity (M1.1)

Migrationها: `services/identity-service/migrations` — در شروع سرویس (`MIGRATE_ON_START=true`) یا با `make -C services/identity-service migrate-up` اجرا می‌شوند.

| جدول | توضیح |
|---|---|
| `users` | `phone_e164` یکتا، `status` (`active`/`blocked`)، `country_code` |
| `roles`, `permissions`, `role_permissions`, `user_roles` | نقش‌های `customer`, `superadmin`, `ops`, `finance`, `support` (seed در `0002`) |
| `devices` | یکتا روی (`user_id`, `device_id`) |
| `sessions` | یک session برای هر ورود؛ `revoked_at` |
| `refresh_tokens` | فقط هش SHA-256؛ `used_at` برای rotation و reuse detection |
| `outbox` | رویداد `UserRegistered` |
| schema `profile`: `profiles`, `addresses` | مرز مالکیت ماژول پروفایل؛ هیچ FK به جداول `public` ندارد تا بعداً قابل جداسازی باشد |

OTP و rate limit فقط در Redis هستند (`otp:{phone}`، `rl:*`، `revoked:sid:*`)؛ هیچ کد OTP در DB ذخیره نمی‌شود.

## catalog (M1.2)

| جدول | توضیح |
|---|---|
| `categories` | `airtime`، `data-bundles` (داده مرجع در migration `0002`)؛ `name_ps` (پشتو) از migration `0003` |
| `operators` | اپراتورهای افغانستان با پیش‌شماره‌های E.164 (`{+9379,+9372}`)؛ غیرفعال‌سازی با `active = false`، هرگز حذف نمی‌شوند. **فهرست نهایی باید با تأمین‌کننده تأیید شود.** |
| `products` | `code` یکتا، `face_value` + `face_currency` (ارز کشور اپراتور، AFN)، `status` با چرخه draft → published → archived → draft، ستون `version` |
| `product_provider_map` | نگاشت محصول به SKU تأمین‌کننده با `priority`؛ فقط داده مرجع برای provider-engine |

کش: خواندنی‌های عمومی در Redis با کلید `catalog:v{gen}:…` و TTL پنج دقیقه. هر تغییر محصول `catalog:cache:gen` را یک واحد بالا می‌برد و همه کلیدهای قبلی بلافاصله بی‌اثر می‌شوند. اگر Redis در دسترس نباشد، پاسخ از Postgres داده می‌شود.

## pricing (M1.3)

| جدول | توضیح |
|---|---|
| `fx_rates` | فقط افزودنی (هیچ update/delete). `rate numeric(20,8)`، `source` و بازه `valid_from`/`valid_until` اجباری (CHECK). نرخ جاری = آخرین نرخ ثبت‌شده‌ای که الان معتبر است. |
| `pricing_rules` | `scope` (`global`/`country`/`operator`/`product`) + `scope_ref`، `margin_bps`، `discount_bps`، `fixed_fee` + `fee_currency` (هر دو یا هیچ‌کدام)، `priority` (عدد کمتر = مقدم)، بازه اعتبار |
| `quotes` | Snapshot کامل: محصول (`product jsonb`)، `face_value`، نرخ (`fx_rate_id` + `fx_rate`)، `rule_id`، `breakdown jsonb`، مبلغ نهایی؛ `expires_at` (۱۰ دقیقه)، `consumed_at` و `consumed_by_order_id` (UNIQUE) برای یک‌بار مصرف |

محاسبه با `math/big.Rat` (بدون float) و گرد کردن half-up در هر مرحله؛ همیشه `پایه + حاشیه + کارمزد − تخفیف + گرد کردن = جمع`. جمع IRR به بالا تا مضرب `ROUND_IRR_TO` (پیش‌فرض ۱۰۰۰ ریال). از میان قوانین معتبر فقط یک قانون اعمال می‌شود: خاص‌ترین scope (product > operator > country > global)، سپس کمترین `priority`، سپس جدیدترین.
pricing داده محصول را از API عمومی catalog می‌خواند (نه از DB آن)؛ اگر catalog در دسترس نباشد 503 `CATALOG_UNAVAILABLE` می‌دهد و هرگز قیمت حدسی صادر نمی‌کند.

## orders (M1.4)

| جدول | توضیح |
|---|---|
| `orders` | `order_no` یکتا (`ORD-YYYYMMDD-NNNNNN` از sequence)، `status` (CHECK روی ۱۰ وضعیت)، `product_snapshot` و `price_snapshot` (jsonb، تغییرناپذیر)، `recipient_msisdn` (CHECK: موبایل افغانستان)، `pay_amount` + `pay_currency`، `payment_id`، `provider_request_id`، `correlation_id`، `idempotency_key` (UNIQUE با `user_id`)، `version` |
| `order_status_history` | فقط افزودنی: `from_status`، `to_status`، `reason`، `actor` (`system`/`user`/`admin`)، `actor_id` |
| `outbox`, `processed_events`, `idempotency_keys` | الگوهای مشترک (`shared/go`) |

ایندکس یکتای `price_snapshot->>'quote_id'` تضمین می‌کند هر quote فقط یک سفارش داشته باشد، حتی اگر pricing اشتباه کند.

## payment (M1.5)

| جدول | توضیح |
|---|---|
| `payment_intents` | یک ردیف برای هر سفارش (`order_id` UNIQUE). `status`: created → redirected → succeeded / failed / expired، و succeeded → partially_refunded → refunded. `authority` (شناسه جلسه بانک، یکتا برای هر درگاه)، `gateway_reference` (شماره پیگیری بانک)، `refunded_amount` (CHECK: بیشتر از مبلغ نیست)، `expires_at`، `version` |
| `payment_attempts` | فقط افزودنی: هر فراخوانی بانک (create / verify / refund) با نتیجه و latency |
| `gateway_callbacks` | فقط افزودنی: هر callback همان‌طور که رسیده، همراه `signature_valid` و `remote_ip`؛ جعلی‌ها هم ذخیره می‌شوند |
| `refunds` | `refund_ref` یکتا (= `Idempotency-Key`)، `status` (pending / completed / failed) |
| `outbox`, `processed_events`, `idempotency_keys` | الگوهای مشترک |
| schema `mockgw` (`sessions`, `refunds`) | فقط برای درگاه آزمایشی (dev و دمو). جدا از داده پرداخت است و در prod استفاده نمی‌شود |

Migration `0002_review_and_guards` ([ADR-0011](../architecture/adr-0011-fraud-controls.md)):
- وضعیت `needs_review` و ستون‌های `review_reason` (`amount_mismatch` / `amount_not_confirmed` / `reference_reused`) و `paid_amount`
- UNIQUE روی (`gateway`, `gateway_reference`): هر رسید بانک فقط یک بار پذیرفته می‌شود

## orders — ضدتقلب و ثبت (migration `0002_risk_and_audit`)

| جدول | توضیح |
|---|---|
| `blocklist` | فقط افزودنی (`kind`: user / msisdn، `action`: block / unblock). آخرین ردیف هر هدف حکم است |
| `risk_events` | هر سفارش ردشده یا تعارض پرداخت، با قاعده و جزئیات |
| `admin_audit` | ثبت هر اکشن مدیر: چه کسی، IP، از کدام سرویس، چه چیزی، قبل/بعد، دلیل. trigger مانع UPDATE، DELETE و TRUNCATE است. زنجیره هش `prev_hash` ← `hash` (SHA-256). شناسه‌ها پشت سر هم‌اند و زیر advisory lock نوشته می‌شوند |
| `refund_approvals` | درخواست و تصمیم بازپرداخت دو نفره. CHECK: `decided_by <> requested_by`. برای هر سفارش فقط یک درخواست باز |

ایندکس (`recipient_msisdn`, `created_at`) برای سقف‌های شماره مقصد اضافه شده است.

## orders و payment — Saga (migrationهای `0003`، M1.7)

orders (`0003_saga`):
- ستون‌های تازه `orders`:
  - `held_reason` / `held_at`: توقف برای بررسی. CHECK: هر دو با هم پر یا خالی.
  - `supplier_review` / `supplier_review_at`: `unknown` | `needs_review`.
  - `dispatch_attempts` / `next_dispatch_at` / `dispatch_error`: dispatcher.
  - `retry_pending` / `retry_count`.
- ایندکس‌ها: `orders_dispatch_idx` (سفارش‌های Paid آماده ارسال)، `orders_held_idx`، `orders_created_asc_idx` (تطبیق).
- `reconciliation_runs` و `reconciliation_mismatches` (فقط افزودنی با trigger، حتی TRUNCATE):
  - مقایسه سه‌طرفه سفارش، پرداخت و شارژ
  - `severity`: `critical` | `warning`
  - وضعیت هر سه طرف در jsonb، **بدون شماره مقصد**

payment (`0003_refund_queue_and_reconciliation`):
- ستون‌های تازه `refunds`: `requested_by` (`admin_api` | `order_event`)، `attempts`، `next_attempt_at`، `last_error` (صف ارسال به بانک).
- `reconciliation_runs` و `reconciliation_mismatches` (فقط افزودنی): اختلاف پرداخت‌های ما با استعلام بانک.

payment (`0004_mock_captured_amount`، `0005_refund_held_payments`، M1.10):
- `mockgw.sessions.captured`: مبلغی که بانک آزمایشی واقعاً برداشته (برای شبیه‌سازی پرداخت ناهماهنگ).
- پرداخت `needs_review` می‌تواند بازپرداخت شود، ولی **حداکثر به اندازه `paid_amount`** (قید `payment_intents_held_refund_chk`). مبلغ نامعلوم ← بازپرداخت صفر ([ADR-0016](../architecture/adr-0016-e2e-held-payment-observability.md)).
- تطبیق‌های شبانه (بانک، تأمین‌کننده، سه‌طرفه) شب‌های ازدست‌رفته هفت روز گذشته را جبران می‌کنند؛ unique index اجرای `schedule` جلوی اجرای دوباره را می‌گیرد.

## provider (M1.6)

| جدول | توضیح |
|---|---|
| `supplier_orders` | یک ردیف برای هر سفارش (`order_id` UNIQUE). `request_hash` (محصول، شماره، مبلغ) جلوی ارسال دوباره با جزئیات دیگر را می‌گیرد. `status`: accepted / processing / unknown / needs_review / succeeded / failed. `version` |
| `provider_requests` | هر درخواست به تأمین‌کننده: `request_ref` یکتا (`TP-<order>-<attempt>`)، `status` (pending → sent → processing / unknown → succeeded / failed / needs_review)، `not_sent`، `normalized_error` (CHECK روی کدهای استاندارد)، `delivered_amount`، `raw_response_redacted` (شماره mask‌شده)، `requested_by` (system یا admin:…)، `polls`، `not_found_count`، `next_poll_at`، `escalated_at`، `version`. **unique index جزئی: حداکثر یک درخواست غیر-failed برای هر سفارش** |
| `provider_health` | آخرین health check هر تأمین‌کننده |
| `provider_callbacks` | فقط افزودنی: هر callback با `signature_valid` و `remote_ip`؛ جعلی‌ها هم ذخیره می‌شوند |
| `reconciliation_runs` | اجرای شبانه (`schedule`، یکی برای هر روز با unique index) و دستی (`manual`) |
| `reconciliation_mismatches` | فقط افزودنی (trigger): اختلاف ما با تأمین‌کننده، با نوع (`status_differs`، `amount_differs`، `unresolved`، `needs_review`، `unexpected_topup`، `missing_at_supplier`) |
| `outbox`, `processed_events`, `idempotency_keys` | الگوهای مشترک |
| schema `mockprov` (`orders`) | دفاتر خود تأمین‌کننده آزمایشی (dev و دمو). در prod استفاده نمی‌شود |

## notification (M1.8)

| جدول | توضیح |
|---|---|
| `notifications` | یک ردیف برای هر پیام. `event_id` UNIQUE و `(order_id, template, channel)` UNIQUE (هر نوع پیام برای هر سفارش حداکثر یک بار). `status`: pending / sent / skipped / failed، به‌همراه `skip_reason`، `language`، `parts`، `attempts`، `last_error`، `send_after`، `next_attempt_at`. **شماره تلفن و متن پیام ذخیره نمی‌شود.** trigger `notifications_final`: حذف ممنوع، و فقط ردیف `pending` قابل تغییر است |
| `processed_events` | الگوی مشترک |

## orders — آزادسازی دونفره (migration `0004_hold_release`، M1.9)

| تغییر | توضیح |
|---|---|
| `refund_approvals.kind` | `refund` یا `release_hold`. ایندکس یکتای «در انتظار» روی `(order_id, kind)`: برای هر سفارش از هر نوع فقط یک درخواست باز. همان CHECK درخواست‌کننده ≠ تصمیم‌گیرنده |

## pricing — تغییر دستی دونفره (migration `0002_change_requests`، M1.9)

| جدول | توضیح |
|---|---|
| `change_requests` | `kind` (fx_rate / pricing_rule)، `payload`، `result` (نرخ محاسبه‌شده، اختلاف با بن‌بست به واحد پایه)، `flagged`، `requested_by`، `reason`، `status`، `decided_by`، `decided_at`، `applied_id`. CHECK: درخواست‌کننده ≠ تصمیم‌گیرنده (بدون حساسیت به حروف)؛ فقط یک نرخ در انتظار؛ trigger `change_requests_final`: حذف ممنوع، ردیف تصمیم‌گرفته نهایی است |
| `fx_rates` | اکنون فقط‌افزودنی (trigger) |

## admin (Django، M1.9)

| جدول | توضیح |
|---|---|
| `auth_user` | کارکنان (رمز با هش Django) |
| `accounts_staffprofile` | نقش (CHECK روی پنج نقش)، راز TOTP رمزنگاری‌شده با AES-GCM، آخرین گام کد (ضد تکرار)، شمارنده خطا و `locked_until` |
| `accounts_auditlog` | دفتر رویداد پنل: فرد، نقش، اقدام، هدف، قبل/بعد، نتیجه، IP، user agent، request id، `prev_hash`، `hash`. trigger: `UPDATE`، `DELETE` و `TRUNCATE` ممنوع |
| `django_session` | نشست‌ها (۳۰ دقیقه بی‌فعالیت) |

داده تجاری (سفارش، پرداخت، نرخ، کاربر) در این database نیست؛ پنل از API داخلی می‌خواند.

## قواعد

- پول: `BIGINT` + ستون ارز؛ نرخ: `numeric(20,8)` ([ADR-0004](../architecture/adr-0004-money-model.md)).
- کلید اصلی: `uuid`؛ زمان‌ها: `timestamptz` (UTC).
- Optimistic locking با ستون `version` روی aggregateهایی که state machine دارند.
- فیلدهای حساس (کلید API تأمین‌کننده) با AES-GCM رمز می‌شوند؛ کلید از secret store.
- Backup روزانه + تست بازیابی ماهانه (اسکریپت‌ها با اولین سرویس دارای داده در فاز ۱ اضافه می‌شوند).
