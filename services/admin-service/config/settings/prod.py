from django.core.exceptions import ImproperlyConfigured

from .base import *  # noqa: F403

if not SECRET_KEY or len(SECRET_KEY) < 40:  # noqa: F405
    raise ImproperlyConfigured("DJANGO_SECRET_KEY(_FILE) is required in prod (at least 40 characters)")
if len(FIELD_ENCRYPTION_KEY) != 64 or set(FIELD_ENCRYPTION_KEY) == {"0"}:  # noqa: F405
    raise ImproperlyConfigured("FIELD_ENCRYPTION_KEY(_FILE) must be 32 random bytes in hex")
if not SERVICE_CLIENT_SECRET:  # noqa: F405
    raise ImproperlyConfigured("SERVICE_CLIENT_SECRET(_FILE) is required")
SESSION_COOKIE_SECURE = True
CSRF_COOKIE_SECURE = True
SECURE_HSTS_SECONDS = 31536000
SECURE_PROXY_SSL_HEADER = ("HTTP_X_FORWARDED_PROTO", "https")
STORAGES = {
    "default": {"BACKEND": "django.core.files.storage.FileSystemStorage"},
    "staticfiles": {"BACKEND": "whitenoise.storage.CompressedManifestStaticFilesStorage"},
}
