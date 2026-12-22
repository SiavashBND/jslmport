"""People management (superadmin only) with the staffing rules of 2026-12:
at most SUPERADMIN_MAX superadmins, at least FINANCE_MIN finance approvers
(two-person approvals need two people). A superadmin cannot lock themself
out. Every change is audited with before and after."""

from django.conf import settings
from django.contrib.auth.models import User
from django.db import transaction

from apps.accounts.models import StaffProfile
from apps.accounts.roles import FINANCE, ROLES, SUPERADMIN

from . import audit


class StaffingError(Exception):
    pass


def active_count(role: str) -> int:
    return StaffProfile.objects.filter(role=role, user__is_active=True).count()


def staffing_warnings() -> list[str]:
    out = []
    n = active_count(FINANCE)
    if n < settings.FINANCE_MIN:
        out.append(f"تعداد تأییدکننده مالی فعال {n} است؛ حداقل {settings.FINANCE_MIN} نفر لازم است تا تأیید دونفره ممکن باشد.")
    if active_count(SUPERADMIN) == 0:
        out.append("هیچ مدیر کل فعالی وجود ندارد.")
    return out


def _check_after(role_changes: dict[str, int]) -> None:
    supers = active_count(SUPERADMIN) + role_changes.get(SUPERADMIN, 0)
    if role_changes.get(SUPERADMIN, 0) > 0 and supers > settings.SUPERADMIN_MAX:
        raise StaffingError(f"حداکثر {settings.SUPERADMIN_MAX} مدیر کل مجاز است.")
    if role_changes.get(SUPERADMIN, 0) < 0 and supers < 1:
        raise StaffingError("آخرین مدیر کل را نمی‌توان حذف کرد.")
    fin_delta = role_changes.get(FINANCE, 0)
    if fin_delta < 0 and active_count(FINANCE) + fin_delta < settings.FINANCE_MIN:
        raise StaffingError(f"تعداد تأییدکننده مالی نباید کمتر از {settings.FINANCE_MIN} شود.")


def _snapshot(s: StaffProfile) -> dict:
    return {"username": s.user.username, "role": s.role, "active": s.user.is_active, "2fa": s.totp_confirmed_at is not None}


def create(request, *, username: str, full_name: str, role: str, password: str) -> StaffProfile:
    if role not in ROLES:
        raise StaffingError("نقش نامعتبر")
    with transaction.atomic():
        StaffProfile.objects.select_for_update().all().exists()  # serialise staffing changes
        if User.objects.filter(username__iexact=username).exists():
            raise StaffingError("این نام کاربری وجود دارد.")
        _check_after({role: 1})
        user = User.objects.create_user(username=username, password=password, first_name=full_name[:150])
        s = StaffProfile.objects.create(user=user, role=role, created_by=request.user.username)
        audit.record(request, "people.created", target_type="staff", target_id=username, after=_snapshot(s))
    return s


def change_role(request, staff: StaffProfile, role: str, reason: str) -> None:
    if role not in ROLES or role == staff.role:
        raise StaffingError("نقش تغییری نکرده است.")
    if staff.user_id == request.user.id:
        raise StaffingError("نقش خودتان را نمی‌توانید تغییر دهید.")
    with transaction.atomic():
        StaffProfile.objects.select_for_update().all().exists()
        before = _snapshot(staff)
        if staff.user.is_active:
            _check_after({role: 1, staff.role: -1})
        staff.role = role
        staff.save(update_fields=["role"])
        audit.record(
            request,
            "people.role_changed",
            target_type="staff",
            target_id=staff.user.username,
            before=before,
            after=dict(_snapshot(staff), reason=reason),
        )


def set_active(request, staff: StaffProfile, active: bool, reason: str) -> None:
    if staff.user_id == request.user.id:
        raise StaffingError("حساب خودتان را نمی‌توانید غیرفعال کنید.")
    with transaction.atomic():
        StaffProfile.objects.select_for_update().all().exists()
        if active == staff.user.is_active:
            return
        before = _snapshot(staff)
        _check_after({staff.role: 1 if active else -1})
        staff.user.is_active = active
        staff.user.save(update_fields=["is_active"])
        if not active:
            from django.contrib.sessions.models import Session

            for sess in Session.objects.all().iterator():  # sign them out everywhere
                if sess.get_decoded().get("_auth_user_id") == str(staff.user_id):
                    sess.delete()
        audit.record(
            request,
            "people.activated" if active else "people.deactivated",
            target_type="staff",
            target_id=staff.user.username,
            before=before,
            after=dict(_snapshot(staff), reason=reason),
        )


def reset_2fa(request, staff: StaffProfile, reason: str) -> None:
    """Lost phone: the person must enrol a new code at next sign-in."""
    if staff.user_id == request.user.id:
        raise StaffingError("ورود دومرحله‌ای خودتان را از اینجا نمی‌توانید بازنشانی کنید.")
    before = _snapshot(staff)
    staff.totp_secret_enc = ""
    staff.totp_confirmed_at = None
    staff.last_totp_step = 0
    staff.save(update_fields=["totp_secret_enc", "totp_confirmed_at", "last_totp_step"])
    audit.record(
        request,
        "people.2fa_reset",
        target_type="staff",
        target_id=staff.user.username,
        before=before,
        after=dict(_snapshot(staff), reason=reason),
    )


def unlock(request, staff: StaffProfile, reason: str) -> None:
    staff.locked_until = None
    staff.failed_attempts = 0
    staff.save(update_fields=["locked_until", "failed_attempts"])
    audit.record(request, "people.unlocked", target_type="staff", target_id=staff.user.username, after={"reason": reason})
