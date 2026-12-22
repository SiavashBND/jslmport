"""Data minimisation: roles that do not need a buyer's number see it masked."""

from apps.accounts.roles import allowed


def mask_phone(value: str | None) -> str:
    if not value:
        return ""
    v = str(value)
    if len(v) < 9:
        return "***"
    return f"{v[:6]}***{v[-4:]}"


def phone_for(role: str | None, value: str | None) -> str:
    return (value or "") if allowed(role, "users.view_full_phone") else mask_phone(value)
