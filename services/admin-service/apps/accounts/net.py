from django.conf import settings
from django.http import HttpRequest


def client_ip(request: HttpRequest) -> str:
    """The admin's IP for the audit log. X-Real-IP is used only when the
    panel sits behind a proxy that overwrites it (TRUST_X_REAL_IP); reached
    directly, a browser could put anything there."""
    if settings.TRUST_X_REAL_IP and request.META.get("HTTP_X_REAL_IP"):
        return request.META["HTTP_X_REAL_IP"][:45]
    return request.META.get("REMOTE_ADDR", "")[:45]


def user_agent(request: HttpRequest) -> str:
    return request.META.get("HTTP_USER_AGENT", "")[:200]
