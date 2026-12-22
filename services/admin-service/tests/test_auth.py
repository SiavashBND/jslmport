"""Two-step login for everyone, lockout, replay protection, sessions."""

import pytest
from django.test import Client, override_settings

from apps.accounts.models import AuditLog, StaffProfile
from apps.accounts.roles import SUPPORT, VIEWER

from .conftest import PASSWORD, code_for, make_staff

pytestmark = pytest.mark.django_db


def test_every_page_needs_a_signed_in_person(fake_api):
    for url in ("/", "/orders/", "/people/", "/audit/"):
        r = Client().get(url)
        assert r.status_code == 302 and r["Location"].startswith("/login/")


def test_password_alone_is_not_enough(fake_api):
    s = make_staff("v1", VIEWER)
    c = Client()
    r = c.post("/login/", {"username": "v1", "password": PASSWORD})
    assert r["Location"] == "/2fa/verify/"
    assert c.get("/orders/")["Location"] == "/2fa/verify/"  # no page before the code
    r = c.post("/2fa/verify/", {"code": code_for(s)})
    assert r.status_code == 302
    assert c.get("/orders/").status_code == 200


def test_first_sign_in_forces_enrollment_and_secret_is_encrypted(fake_api):
    s = make_staff("new1", SUPPORT, enrolled=False)
    c = Client()
    assert c.post("/login/", {"username": "new1", "password": PASSWORD})["Location"] == "/2fa/setup/"
    assert c.get("/orders/")["Location"] == "/2fa/setup/"
    page = c.get("/2fa/setup/")
    s.refresh_from_db()
    secret = s.totp_secret()
    assert secret and secret not in s.totp_secret_enc  # stored encrypted (AES-GCM)
    assert page.status_code == 200
    assert c.post("/2fa/setup/", {"code": "000000"}).status_code == 200
    c.post("/2fa/setup/", {"code": code_for(s)})
    s.refresh_from_db()
    assert s.totp_confirmed_at is not None
    assert c.get("/orders/").status_code == 200


def test_a_code_works_only_once(fake_api):
    s = make_staff("v2", VIEWER)
    code = code_for(s)
    c1 = Client()
    c1.post("/login/", {"username": "v2", "password": PASSWORD})
    c1.post("/2fa/verify/", {"code": code})
    c2 = Client()
    c2.post("/login/", {"username": "v2", "password": PASSWORD})
    r = c2.post("/2fa/verify/", {"code": code})  # replayed
    assert r.status_code == 200 and "قبلاً" in r.content.decode()
    assert c2.get("/orders/").status_code == 302


@override_settings(LOGIN_MAX_FAILURES=5, LOGIN_LOCK_MINUTES=15)
def test_lockout_after_five_failures(fake_api):
    make_staff("v3", VIEWER)
    for _ in range(5):
        Client().post("/login/", {"username": "v3", "password": "wrong"})
    s = StaffProfile.objects.get(user__username="v3")
    assert s.locked_until is not None
    r = Client().post("/login/", {"username": "v3", "password": PASSWORD})  # right password, still locked
    assert r.status_code == 200
    assert AuditLog.objects.filter(action="login.locked", outcome="denied").exists()


@override_settings(LOGIN_MAX_FAILURES=5)
def test_wrong_codes_lock_too(fake_api):
    s = make_staff("v4", VIEWER)
    c = Client()
    c.post("/login/", {"username": "v4", "password": PASSWORD})
    for _ in range(5):
        c.post("/2fa/verify/", {"code": "123456"})
    s.refresh_from_db()
    assert s.locked_until is not None
    r = c.post("/2fa/verify/", {"code": code_for(s)})
    assert "/orders/" not in r.get("Location", "")
    assert Client().get("/orders/").status_code == 302


def test_unknown_user_gets_the_same_answer(fake_api):
    make_staff("v5", VIEWER)
    a = Client().post("/login/", {"username": "nobody", "password": "x"}).content.decode()
    b = Client().post("/login/", {"username": "v5", "password": "x"}).content.decode()
    assert "msg error" in a and "msg error" in b
    assert a.split('class="msg error">')[1][:60] == b.split('class="msg error">')[1][:60]


def test_account_without_role_cannot_sign_in(fake_api):
    from django.contrib.auth.models import User

    User.objects.create_user(username="norole", password=PASSWORD)
    r = Client().post("/login/", {"username": "norole", "password": PASSWORD})
    assert r.status_code == 200


def test_deactivated_person_is_signed_out(fake_api):
    from .conftest import signed_in

    s = make_staff("v6", VIEWER)
    c = signed_in(s)
    assert c.get("/orders/").status_code == 200
    s.user.is_active = False
    s.user.save()
    assert c.get("/orders/").status_code == 302


def test_open_redirect_is_refused(fake_api):
    s = make_staff("v7", VIEWER)
    c = Client()
    c.post("/login/?next=https://evil.example/", {"username": "v7", "password": PASSWORD, "next": "https://evil.example/"})
    r = c.post("/2fa/verify/", {"code": code_for(s)})
    assert r["Location"] == "/"


def test_logout_is_post_only_and_csrf_protected(fake_api):
    from .conftest import signed_in

    s = make_staff("v8", VIEWER)
    c = signed_in(s)
    assert c.get("/logout/").status_code == 405
    strict = Client(enforce_csrf_checks=True)
    strict.force_login(s.user)
    assert strict.post("/logout/").status_code == 403


def test_security_headers(fake_api):
    r = Client().get("/login/")
    assert r["X-Frame-Options"] == "DENY"
    assert "frame-ancestors 'none'" in r["Content-Security-Policy"]
    assert r["Cache-Control"] == "no-store"
    assert r["X-Request-ID"]
