"""Sign-in: password, then a 6-digit code from an authenticator app.

Two-step login is mandatory for every role (decision of 2026-12). After
LOGIN_MAX_FAILURES wrong passwords or codes the account is locked for
LOGIN_LOCK_MINUTES. Every attempt is audited. Unknown usernames get the same
answer as wrong passwords."""

import base64
import io
from datetime import timedelta

import qrcode
import qrcode.image.svg
from django.conf import settings
from django.contrib.auth import authenticate, login, logout
from django.contrib.auth.models import User
from django.db import transaction
from django.shortcuts import redirect, render
from django.utils import timezone
from django.utils.http import url_has_allowed_host_and_scheme
from django.views.decorators.http import require_http_methods, require_POST

from services import audit

from . import totp
from .models import StaffProfile

GENERIC_ERROR = "نام کاربری، رمز یا کد درست نیست، یا حساب موقتاً قفل است."


def _locked(staff: StaffProfile) -> bool:
    return bool(staff.locked_until and staff.locked_until > timezone.now())


def _fail(staff: StaffProfile) -> None:
    with transaction.atomic():
        s = StaffProfile.objects.select_for_update().get(pk=staff.pk)
        s.failed_attempts += 1
        if s.failed_attempts >= settings.LOGIN_MAX_FAILURES:
            s.locked_until = timezone.now() + timedelta(minutes=settings.LOGIN_LOCK_MINUTES)
            s.failed_attempts = 0
        s.save(update_fields=["failed_attempts", "locked_until"])
        staff.locked_until = s.locked_until


def _safe_next(request, default="/") -> str:
    nxt = request.POST.get("next") or request.GET.get("next") or default
    if url_has_allowed_host_and_scheme(nxt, allowed_hosts={request.get_host()}, require_https=request.is_secure()):
        return nxt
    return default


@require_http_methods(["GET", "POST"])
def login_view(request):
    if request.user.is_authenticated and request.session.get("2fa_ok"):
        return redirect("/")
    error = ""
    if request.method == "POST":
        username = request.POST.get("username", "").strip()[:150]
        password = request.POST.get("password", "")
        user_obj = User.objects.filter(username__iexact=username).select_related("staff").first()
        staff = getattr(user_obj, "staff", None) if user_obj else None
        if staff is not None and _locked(staff):
            audit.record(request, "login.locked", outcome="denied", actor=username, target_type="staff", target_id=username)
            error = GENERIC_ERROR
        else:
            user = authenticate(request, username=user_obj.username if user_obj else username, password=password)
            if user is None or staff is None:
                if staff is not None:
                    _fail(staff)
                audit.record(request, "login.failed", outcome="denied", actor=username, target_type="staff", target_id=username)
                error = GENERIC_ERROR
            else:
                login(request, user)  # rotates the session key
                request.session["2fa_ok"] = False
                request.session["next"] = _safe_next(request)
                audit.record(request, "login.password_ok", target_type="staff", target_id=user.username)
                return redirect("/2fa/setup/" if staff.totp_confirmed_at is None else "/2fa/verify/")
    return render(request, "accounts/login.html", {"error": error, "next": request.GET.get("next", "")})


def _pending_staff(request):
    if not request.user.is_authenticated:
        return None
    return getattr(request.user, "staff", None)


def _finish(request, staff: StaffProfile, step: int):
    with transaction.atomic():
        s = StaffProfile.objects.select_for_update().get(pk=staff.pk)
        if step <= s.last_totp_step:  # already used: replay
            return False
        s.last_totp_step = step
        s.failed_attempts = 0
        s.locked_until = None
        if s.totp_confirmed_at is None:
            s.totp_confirmed_at = timezone.now()
        s.save(update_fields=["last_totp_step", "failed_attempts", "locked_until", "totp_confirmed_at"])
    request.session.cycle_key()
    request.session["2fa_ok"] = True
    return True


def _qr_data_uri(uri: str) -> str:
    img = qrcode.make(uri, image_factory=qrcode.image.svg.SvgPathImage, box_size=8)
    buf = io.BytesIO()
    img.save(buf)
    return "data:image/svg+xml;base64," + base64.b64encode(buf.getvalue()).decode()


@require_http_methods(["GET", "POST"])
def setup_2fa(request):
    staff = _pending_staff(request)
    if staff is None:
        return redirect("/login/")
    if staff.totp_confirmed_at is not None:
        return redirect("/2fa/verify/")
    if not staff.totp_secret_enc:
        staff.set_totp_secret(totp.new_secret())
        staff.save(update_fields=["totp_secret_enc"])
    secret = staff.totp_secret()
    error = ""
    if request.method == "POST":
        if _locked(staff):
            error = GENERIC_ERROR
        else:
            step = totp.matching_step(secret, request.POST.get("code", ""))
            if step is not None and _finish(request, staff, step):
                audit.record(request, "2fa.enrolled", target_type="staff", target_id=request.user.username)
                return redirect(request.session.pop("next", "/") or "/")
            _fail(staff)
            audit.record(request, "2fa.enroll_failed", outcome="denied", target_type="staff", target_id=request.user.username)
            error = "کد درست نیست."
    uri = totp.provisioning_uri(secret, request.user.username, settings.ISSUER_NAME)
    return render(request, "accounts/setup_2fa.html", {"qr": _qr_data_uri(uri), "secret": secret, "error": error})


@require_http_methods(["GET", "POST"])
def verify_2fa(request):
    staff = _pending_staff(request)
    if staff is None:
        return redirect("/login/")
    if staff.totp_confirmed_at is None:
        return redirect("/2fa/setup/")
    error = ""
    if request.method == "POST":
        if _locked(staff):
            audit.record(request, "2fa.locked", outcome="denied", target_type="staff", target_id=request.user.username)
            logout(request)
            return render(request, "accounts/login.html", {"error": GENERIC_ERROR})
        step = totp.matching_step(staff.totp_secret(), request.POST.get("code", ""))
        if step is not None and _finish(request, staff, step):
            audit.record(request, "login.ok", target_type="staff", target_id=request.user.username)
            return redirect(request.session.pop("next", "/") or "/")
        _fail(staff)
        audit.record(request, "2fa.failed", outcome="denied", target_type="staff", target_id=request.user.username)
        error = "کد درست نیست یا قبلاً استفاده شده است."
    return render(request, "accounts/verify_2fa.html", {"error": error})


@require_POST
def logout_view(request):
    if request.user.is_authenticated:
        audit.record(request, "logout", target_type="staff", target_id=request.user.username)
    logout(request)
    return redirect("/login/")
