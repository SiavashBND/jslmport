import re
import uuid

from django.shortcuts import redirect

from .request_context import reset_request_id, set_request_id

_SAFE_ID = re.compile(r"^[A-Za-z0-9._-]{1,64}$")

# Pages a signed-in person may open before finishing two-step login.
OPEN_PATHS = ("/login/", "/logout/", "/2fa/", "/healthz", "/static/")


class RequestIDMiddleware:
    def __init__(self, get_response):
        self.get_response = get_response

    def __call__(self, request):
        rid = request.META.get("HTTP_X_REQUEST_ID", "")
        if not _SAFE_ID.match(rid):
            rid = str(uuid.uuid4())
        request.request_id = rid
        token = set_request_id(rid)
        try:
            response = self.get_response(request)
        finally:
            reset_request_id(token)
        response["X-Request-ID"] = rid
        response.setdefault("Cache-Control", "no-store")
        response.setdefault(
            "Content-Security-Policy",
            "default-src 'self'; img-src 'self' data:; style-src 'self'; script-src 'self'; frame-ancestors 'none'; form-action 'self'",
        )
        return response


class TwoFactorRequiredMiddleware:
    """Every page needs a person who passed both steps: password, then a
    6-digit code. Staff without a role or a confirmed code are sent to set
    one up; inactive accounts are signed out."""

    def __init__(self, get_response):
        self.get_response = get_response

    def __call__(self, request):
        path = request.path
        if path.startswith(OPEN_PATHS):
            return self.get_response(request)
        user = request.user
        if not user.is_authenticated:
            return redirect(f"/login/?next={path}" if path != "/" else "/login/")
        staff = getattr(user, "staff", None)
        if staff is None or not user.is_active:
            from django.contrib.auth import logout

            logout(request)
            return redirect("/login/")
        if not request.session.get("2fa_ok"):
            return redirect("/2fa/setup/" if staff.totp_confirmed_at is None else "/2fa/verify/")
        request.staff = staff
        return self.get_response(request)
