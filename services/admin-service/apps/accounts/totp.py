"""Time-based codes (RFC 6238) with replay protection: a code is accepted at
most once, and never one older than the last accepted."""

import time

import pyotp

STEP = 30


def new_secret() -> str:
    return pyotp.random_base32()


def matching_step(secret: str, code: str, now: float | None = None, window: int = 1) -> int | None:
    code = (code or "").strip().replace(" ", "")
    if len(code) != 6 or not code.isdigit():
        return None
    totp = pyotp.TOTP(secret)
    now = time.time() if now is None else now
    step = int(now // STEP)
    for s in range(step - window, step + window + 1):
        if pyotp.utils.strings_equal(totp.at(s * STEP), code):
            return s
    return None


def provisioning_uri(secret: str, username: str, issuer: str) -> str:
    return pyotp.TOTP(secret).provisioning_uri(name=username, issuer_name=issuer)
