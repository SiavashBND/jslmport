from .base import *  # noqa: F403
from .base import database, env

SECRET_KEY = "test-only-secret-key-0123456789-abcdefghijklmnop"  # noqa: S105
FIELD_ENCRYPTION_KEY = "11" * 32
SERVICE_CLIENT_SECRET = "test"  # noqa: S105
# Postgres when TEST_DATABASE_URL is set (immutability triggers), else SQLite.
DATABASES = {"default": database(env("TEST_DATABASE_URL"))}
if DATABASES["default"]["ENGINE"].endswith("sqlite3"):
    DATABASES["default"]["NAME"] = ":memory:"
PASSWORD_HASHERS = ["django.contrib.auth.hashers.MD5PasswordHasher"]
LOGGING = {"version": 1, "disable_existing_loggers": True}
TRUST_X_REAL_IP = True
