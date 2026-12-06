# ADR-0006: احراز هویت با OTP، JWT (RS256) و Refresh Token چرخشی

- وضعیت: پذیرفته‌شده
- تاریخ: 2026-12-06

## زمینه
کاربران با شماره موبایل (ایران و افغانستان) وارد می‌شوند. همه سرویس‌ها باید توکن را بدون تماس با identity-service بررسی کنند، اما logout و شناسایی سرقت توکن هم لازم است.

## تصمیم
**OTP**
- شماره به E.164 نرمال می‌شود (ارقام فارسی، `00`، `09…` ← `+98`). فقط موبایل‌های `IR` و `AF` پذیرفته می‌شوند (`ALLOWED_PHONE_COUNTRIES`).
- کد ۶ رقمی با `crypto/rand` ساخته می‌شود. در Redis (`otp:{phone}`) فقط **HMAC-SHA256(pepper, phone, code)** ذخیره می‌شود، با TTL دو دقیقه. بررسی کد و شمارش تلاش در یک اسکریپت Lua اتمیک است و بعد از ۵ تلاش کد حذف می‌شود.
- Rate limit درخواست کد: ۱ در دقیقه و ۵ در ساعت، **هم برای هر شماره و هم برای هر IP** (`shared/go/ratelimit`، fixed window در Redis). Gateway هم مسیر `/api/v1/auth/otp/` را محدود می‌کند.
- اولین verify موفق کاربر را می‌سازد (نقش `customer`، پروفایل پیش‌فرض، رویداد `UserRegistered` از طریق outbox).

**Access token**
- JWT با امضای RS256 و عمر ۱۵ دقیقه. Claimها: `iss`, `aud`, `sub`, `sid`, `roles`, `typ=access`, `jti`. هدر `kid` = thumbprint کلید (RFC 7638).
- کلید عمومی در `/.well-known/jwks.json` منتشر می‌شود. سرویس‌ها با `shared/go/auth` (کش JWKS، فقط RS256، `exp` الزامی) توکن را محلی بررسی می‌کنند.
- چرخش کلید: کلید جدید امضا می‌کند و کلیدهای قبلی (`JWT_EXTRA_PUBLIC_KEY_FILES`) تا انقضای آخرین توکن در JWKS می‌مانند.
- کلید خصوصی secret است: در dev فایل `infrastructure/secrets/identity-jwt.pem` (gitignore، ساخته `make certs`) به‌صورت Docker secret؛ در prod از secret store.

**Refresh token و Session**
- توکن تصادفی ۳۲ بایتی، عمر ۳۰ روز. در DB فقط SHA-256 آن ذخیره می‌شود.
- **Rotation:** هر refresh توکن قبلی را مصرف‌شده علامت می‌زند و توکن جدید در همان session می‌دهد.
- **Reuse detection:** ارائه توکن مصرف‌شده یعنی احتمال سرقت؛ کل session باطل می‌شود و پاسخ `REFRESH_TOKEN_REUSED` (401) است.
- logout یا ابطال session در Redis (`revoked:sid:{id}`) تا پایان عمر access token ثبت می‌شود. middleware سرویس identity این را بررسی می‌کند تا access token آن session فوراً بی‌اثر شود. بقیه سرویس‌ها به عمر کوتاه ۱۵ دقیقه‌ای تکیه می‌کنند.

**SMS**
- پشت interface `SMSSender`. در dev از `mock` استفاده می‌شود: پیام ۱۰ دقیقه در Redis می‌ماند و از `GET /internal/v1/dev/sms/last` (فقط شبکه داخلی؛ فقط وقتی `ENVIRONMENT` غیر از staging/prod است) خوانده می‌شود. متن پیام هرگز لاگ نمی‌شود. config، `SMS_PROVIDER=mock` را در prod رد می‌کند.
- ارائه‌دهنده SMS واقعی در M1.11 اضافه می‌شود.

## پیامدها
- + بررسی توکن در همه سرویس‌ها بدون فراخوانی شبکه انجام می‌شود. سرقت refresh token قابل تشخیص است. هیچ کد OTP یا توکنی به‌صورت خام ذخیره نمی‌شود.
- − ابطال فوری access token فقط در identity-service اعمال می‌شود؛ در بقیه سرویس‌ها حداکثر ۱۵ دقیقه طول می‌کشد.
- − rate limit مبتنی بر IP پشت NAT مشترک (مثلاً اپراتور موبایل) ممکن است کاربران واقعی را محدود کند؛ آستانه‌ها قابل تنظیم‌اند (`OTP_RATE_PER_MINUTE`, `OTP_RATE_PER_HOUR`).
- توکن سرویس (service account JWT با scope `admin`) برای Django در M1.9 اضافه می‌شود؛ `shared/go/auth` از قبل `typ=service` و `RequireScope` را پشتیبانی می‌کند.
