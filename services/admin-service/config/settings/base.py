"""Admin panel settings. Secrets come from files or the environment, never
from code. The panel's own database holds only staff accounts, roles, 2FA
secrets (encrypted) and the audit log; everything else is read and changed
through the Go services' internal APIs (CLAUDE.md rule 7)."""

import os
from pathlib import Path
from urllib.parse import unquote, urlparse

BASE_DIR = Path(__file__).resolve().parent.parent.parent


def env(name: str, default: str = "") -> str:
    return os.environ.get(name, default)


def secret(name: str, default: str = "") -> str:
    """NAME from the environment, or the content of the file NAME_FILE."""
    path = env(name + "_FILE")
    if path:
        return Path(path).read_text(encoding="utf-8").strip()
    return env(name, default)


def database(url: str) -> dict:
    if not url:
        return {"ENGINE": "django.db.backends.sqlite3", "NAME": BASE_DIR / "dev.sqlite3"}
    u = urlparse(url)
    return {
        "ENGINE": "django.db.backends.postgresql",
        "NAME": u.path.lstrip("/"),
        "USER": unquote(u.username or ""),
        "PASSWORD": unquote(u.password or ""),
        "HOST": u.hostname or "",
        "PORT": str(u.port or 5432),
        "CONN_MAX_AGE": 60,
    }


SECRET_KEY = secret("DJANGO_SECRET_KEY")
DEBUG = False
ALLOWED_HOSTS = [h for h in env("ALLOWED_HOSTS", "localhost,127.0.0.1").split(",") if h]

INSTALLED_APPS = [
    "django.contrib.auth",
    "django.contrib.contenttypes",
    "django.contrib.sessions",
    "django.contrib.messages",
    "django.contrib.staticfiles",
    "apps.accounts",
    "apps.panel",
]

MIDDLEWARE = [
    "django.middleware.security.SecurityMiddleware",
    "whitenoise.middleware.WhiteNoiseMiddleware",
    "apps.accounts.middleware.RequestIDMiddleware",
    "django.contrib.sessions.middleware.SessionMiddleware",
    "django.middleware.common.CommonMiddleware",
    "django.middleware.csrf.CsrfViewMiddleware",
    "django.contrib.auth.middleware.AuthenticationMiddleware",
    "apps.accounts.middleware.TwoFactorRequiredMiddleware",
    "django.contrib.messages.middleware.MessageMiddleware",
    "django.middleware.clickjacking.XFrameOptionsMiddleware",
]

ROOT_URLCONF = "config.urls"
TEMPLATES = [
    {
        "BACKEND": "django.template.backends.django.DjangoTemplates",
        "DIRS": [BASE_DIR / "templates"],
        "APP_DIRS": True,
        "OPTIONS": {
            "context_processors": [
                "django.template.context_processors.request",
                "django.contrib.auth.context_processors.auth",
                "django.contrib.messages.context_processors.messages",
                "apps.accounts.context.staff",
            ],
        },
    }
]
WSGI_APPLICATION = "config.wsgi.application"

DATABASES = {"default": database(env("DATABASE_URL"))}
DEFAULT_AUTO_FIELD = "django.db.models.BigAutoField"

AUTH_PASSWORD_VALIDATORS = [
    {"NAME": "django.contrib.auth.password_validation.UserAttributeSimilarityValidator"},
    {"NAME": "django.contrib.auth.password_validation.MinimumLengthValidator", "OPTIONS": {"min_length": 12}},
    {"NAME": "django.contrib.auth.password_validation.CommonPasswordValidator"},
    {"NAME": "django.contrib.auth.password_validation.NumericPasswordValidator"},
]
LOGIN_URL = "/login/"

LANGUAGE_CODE = "fa"
TIME_ZONE = "Asia/Tehran"
USE_I18N = False
USE_TZ = True

STATIC_URL = "/static/"
STATIC_ROOT = BASE_DIR / "staticfiles"
STATICFILES_DIRS = [BASE_DIR / "static"]

# Sessions: short, idle timeout, never readable by scripts or other sites.
SESSION_COOKIE_AGE = 30 * 60
SESSION_SAVE_EVERY_REQUEST = True
SESSION_EXPIRE_AT_BROWSER_CLOSE = True
SESSION_COOKIE_HTTPONLY = True
SESSION_COOKIE_SAMESITE = "Strict"
CSRF_COOKIE_HTTPONLY = True
CSRF_COOKIE_SAMESITE = "Strict"
X_FRAME_OPTIONS = "DENY"
SECURE_CONTENT_TYPE_NOSNIFF = True
SECURE_REFERRER_POLICY = "same-origin"

# Go services (internal network). The panel's service account holds scope
# "admin" only; it cannot refund at the bank or write rates directly.
SERVICES = {
    "identity": env("IDENTITY_URL", "http://identity-service:8101"),
    "catalog": env("CATALOG_URL", "http://catalog-service:8102"),
    "pricing": env("PRICING_URL", "http://pricing-service:8103"),
    "orders": env("ORDER_URL", "http://order-service:8104"),
    "payments": env("PAYMENT_URL", "http://payment-service:8105"),
    "providers": env("PROVIDER_URL", "http://provider-engine:8106"),
    "notifications": env("NOTIFICATION_URL", "http://notification-service:8107"),
}
SERVICE_CLIENT_ID = env("SERVICE_CLIENT_ID", "admin-service")
SERVICE_CLIENT_SECRET = secret("SERVICE_CLIENT_SECRET")
SERVICE_TIMEOUT_SECONDS = float(env("SERVICE_TIMEOUT_SECONDS", "5"))

# Key that encrypts 2FA secrets in the panel database (32 bytes, hex).
FIELD_ENCRYPTION_KEY = secret("FIELD_ENCRYPTION_KEY")

# Panel policy (decision of 2026-12).
SUPERADMIN_MAX = int(env("SUPERADMIN_MAX", "2"))
FINANCE_MIN = int(env("FINANCE_MIN", "2"))
LOGIN_MAX_FAILURES = int(env("LOGIN_MAX_FAILURES", "5"))
LOGIN_LOCK_MINUTES = int(env("LOGIN_LOCK_MINUTES", "15"))
SUPPORT_PHONE = env("SUPPORT_PHONE", "021-0000-0000")
ISSUER_NAME = env("TOTP_ISSUER", "Topup Admin")

LOGGING = {
    "version": 1,
    "disable_existing_loggers": False,
    "formatters": {"json": {"()": "apps.accounts.logging.JSONFormatter"}},
    "handlers": {"stdout": {"class": "logging.StreamHandler", "formatter": "json"}},
    "root": {"handlers": ["stdout"], "level": env("LOG_LEVEL", "INFO").upper()},
    "loggers": {"django.request": {"level": "ERROR"}},
}

# FX sources by policy (pricing-service checks them again): AFN from Da
# Afghanistan Bank; the second source of the pay-currency leg (Iran: Bonbast).
FX_AFN_SOURCE = env("FX_AFN_SOURCE", "dab")
FX_REFERENCE_SOURCE = env("FX_REFERENCE_SOURCE", "bonbast")
# Name of the pay currency in the FX form (Iran: ریال; Arika: یورو).
PAY_CURRENCY_NAME = env("PAY_CURRENCY_NAME", "ریال")
FX_REFERENCE_NAME = env("FX_REFERENCE_NAME", "بن‌بست")

# Behind a proxy that sets X-Real-IP (gateway), trust it for the audit log.
TRUST_X_REAL_IP = env("TRUST_X_REAL_IP", "false").lower() == "true"
