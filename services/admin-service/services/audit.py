"""Writes the panel's audit log: who did what, before and after, from where."""

from django.utils import timezone

from apps.accounts.models import AuditLog
from apps.accounts.net import client_ip, user_agent


def record(
    request,
    action: str,
    outcome: str = "ok",
    target_type: str = "",
    target_id: str = "",
    before=None,
    after=None,
    actor: str | None = None,
    role: str | None = None,
) -> AuditLog:
    user = getattr(request, "user", None)
    signed_in = bool(user and user.is_authenticated)
    staff = (getattr(request, "staff", None) or getattr(user, "staff", None)) if signed_in else None
    entry = AuditLog(
        at=timezone.now(),
        actor=(actor or (user.username if signed_in else "anonymous"))[:150],
        role=(role or (staff.role if staff else ""))[:20],
        action=action[:80],
        target_type=target_type[:40],
        target_id=str(target_id)[:100],
        outcome=outcome[:20],
        before=before,
        after=after,
        ip=client_ip(request),
        user_agent=user_agent(request),
        request_id=getattr(request, "request_id", "")[:64],
    )
    entry.save()
    return entry
