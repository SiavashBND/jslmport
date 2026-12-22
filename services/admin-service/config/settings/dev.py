from .base import *  # noqa: F403
from .base import env

DEBUG = env("DEBUG", "false").lower() == "true"
SECRET_KEY = SECRET_KEY or "dev-only-not-secret-change-me-0123456789"  # noqa: F405,S105
FIELD_ENCRYPTION_KEY = FIELD_ENCRYPTION_KEY or "00" * 32  # noqa: F405
