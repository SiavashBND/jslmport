"""AES-GCM for secrets kept in the panel database (2FA secrets)."""

import base64
import os

from cryptography.hazmat.primitives.ciphers.aead import AESGCM
from django.conf import settings


def _key() -> bytes:
    key = bytes.fromhex(settings.FIELD_ENCRYPTION_KEY)
    if len(key) != 32:
        raise ValueError("FIELD_ENCRYPTION_KEY must be 32 bytes (64 hex characters)")
    return key


def encrypt(plain: str, context: str) -> str:
    nonce = os.urandom(12)
    ct = AESGCM(_key()).encrypt(nonce, plain.encode(), context.encode())
    return base64.b64encode(nonce + ct).decode()


def decrypt(token: str, context: str) -> str:
    raw = base64.b64decode(token)
    return AESGCM(_key()).decrypt(raw[:12], raw[12:], context.encode()).decode()
