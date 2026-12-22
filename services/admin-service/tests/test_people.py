"""Staffing rules: at most 2 superadmins, at least 2 finance approvers."""

import pytest
from django.test import override_settings

from apps.accounts.models import AuditLog, StaffProfile
from apps.accounts.roles import FINANCE, SUPERADMIN, SUPPORT

from .conftest import make_staff, signed_in

pytestmark = pytest.mark.django_db
NEW = {"full_name": "Someone", "password": "Another-Strong-Pass-77"}


@override_settings(SUPERADMIN_MAX=2)
def test_superadmin_cap(fake_api):
    root = make_staff("root", SUPERADMIN)
    c = signed_in(root)
    c.post("/people/", dict(NEW, username="root2", role=SUPERADMIN))
    r = c.post("/people/", dict(NEW, username="root3", role=SUPERADMIN), follow=True)
    assert "حداکثر 2" in r.content.decode()
    assert StaffProfile.objects.filter(role=SUPERADMIN).count() == 2


@override_settings(FINANCE_MIN=2)
def test_finance_minimum(fake_api):
    c = signed_in(make_staff("root", SUPERADMIN))
    f1, f2 = make_staff("f1", FINANCE), make_staff("f2", FINANCE)
    r = c.post(f"/people/{f1.id}/deactivate/", {"reason": "left the company"}, follow=True)
    assert "کمتر از 2" in r.content.decode()
    r = c.post(f"/people/{f2.id}/role/", {"role": SUPPORT, "reason": "moved team"}, follow=True)
    assert "کمتر از 2" in r.content.decode()
    make_staff("f3", FINANCE)
    c.post(f"/people/{f1.id}/deactivate/", {"reason": "left the company"})
    f1.user.refresh_from_db()
    assert not f1.user.is_active
    assert "حداقل 2" not in c.get("/").content.decode()


@override_settings(FINANCE_MIN=2)
def test_dashboard_warns_when_finance_is_short(fake_api):
    c = signed_in(make_staff("root", SUPERADMIN))
    make_staff("f1", FINANCE)
    assert "حداقل 2" in c.get("/").content.decode()


def test_cannot_lock_yourself_out(fake_api):
    root = make_staff("root", SUPERADMIN)
    c = signed_in(root)
    for action, data in (
        ("deactivate", {"reason": "oops!"}),
        ("role", {"role": SUPPORT, "reason": "oops!"}),
        ("reset_2fa", {"reason": "oops!"}),
    ):
        c.post(f"/people/{root.id}/{action}/", data)
    root.refresh_from_db()
    root.user.refresh_from_db()
    assert root.role == SUPERADMIN and root.user.is_active and root.totp_confirmed_at


def test_people_changes_are_audited_with_before_and_after(fake_api):
    c = signed_in(make_staff("root", SUPERADMIN))
    s = make_staff("sup", SUPPORT)
    c.post(f"/people/{s.id}/reset_2fa/", {"reason": "lost phone"})
    e = AuditLog.objects.get(action="people.2fa_reset")
    assert e.before["2fa"] is True and e.after["2fa"] is False and e.after["reason"] == "lost phone"
    s.refresh_from_db()
    assert s.totp_confirmed_at is None and s.totp_secret_enc == ""


def test_weak_password_is_refused(fake_api):
    c = signed_in(make_staff("root", SUPERADMIN))
    c.post("/people/", {"username": "weak", "full_name": "x", "role": SUPPORT, "password": "123456789012"})
    assert not StaffProfile.objects.filter(user__username="weak").exists()


def test_bootstrap_command_creates_one_superadmin(tmp_path):
    from django.core.management import call_command

    pw = tmp_path / "pw"
    pw.write_text("Bootstrap-Strong-Pass-42\n")
    call_command("create_superadmin", "--username", "boot", "--password-file", str(pw))
    call_command("create_superadmin", "--username", "boot2", "--password-file", str(pw))
    assert list(StaffProfile.objects.values_list("user__username", flat=True)) == ["boot"]
    assert AuditLog.objects.filter(action="people.created", actor="bootstrap").count() == 1
