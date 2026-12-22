"""The panel's audit log: append-only, hash-chained, tamper-evident."""

import os

import pytest
from django.db import connection
from django.test import RequestFactory

from apps.accounts.models import AuditLog, ImmutableError, verify_chain
from services import audit

pytestmark = pytest.mark.django_db


def _req(ip="10.0.0.9"):
    r = RequestFactory().get("/", HTTP_X_REAL_IP=ip, HTTP_USER_AGENT="pytest")
    from django.contrib.auth.models import AnonymousUser

    r.user = AnonymousUser()
    r.request_id = "rid-1"
    return r


def test_chain_links_every_entry():
    for i in range(3):
        audit.record(_req(), f"test.{i}", actor="alice", target_type="order", target_id=str(i), after={"i": i})
    entries = list(AuditLog.objects.order_by("id"))
    assert entries[0].prev_hash == "0" * 64
    assert all(b.prev_hash == a.hash for a, b in zip(entries, entries[1:], strict=False))
    assert entries[0].ip == "10.0.0.9" and entries[0].user_agent == "pytest" and entries[0].request_id == "rid-1"
    assert verify_chain() == {"ok": True, "checked": 3, "broken_at": None}


def test_model_refuses_change_and_delete():
    e = audit.record(_req(), "test.x", actor="alice")
    e.action = "test.changed"
    with pytest.raises(ImmutableError):
        e.save()
    with pytest.raises(ImmutableError):
        e.delete()


def test_tampering_is_detected():
    for i in range(3):
        audit.record(_req(), f"test.{i}", actor="alice")
    middle = AuditLog.objects.order_by("id")[1]
    if connection.vendor == "postgresql":
        pytest.skip("the database refuses the change itself (see the next test)")
    AuditLog.objects.filter(pk=middle.pk).update(actor="mallory")  # bypasses the model, like raw SQL
    res = verify_chain()
    assert res["ok"] is False and res["broken_at"] == middle.pk


@pytest.mark.skipif(not os.environ.get("TEST_DATABASE_URL"), reason="needs PostgreSQL (TEST_DATABASE_URL)")
def test_database_refuses_update_delete_truncate():
    from django.db import DatabaseError, transaction

    e = audit.record(_req(), "test.pg", actor="alice")
    for sql in ("UPDATE accounts_auditlog SET actor='mallory' WHERE id=%s", "DELETE FROM accounts_auditlog WHERE id=%s"):
        with pytest.raises(DatabaseError), transaction.atomic(), connection.cursor() as c:
            c.execute(sql, [e.pk])
    with pytest.raises(DatabaseError), transaction.atomic(), connection.cursor() as c:
        c.execute("TRUNCATE accounts_auditlog")
    assert AuditLog.objects.filter(pk=e.pk, actor="alice").exists()


@pytest.mark.skipif(not os.environ.get("TEST_DATABASE_URL"), reason="needs PostgreSQL (TEST_DATABASE_URL)")
def test_database_refuses_unknown_role():
    from django.contrib.auth.models import User
    from django.db import IntegrityError, transaction

    from apps.accounts.models import StaffProfile

    u = User.objects.create_user("r1")
    with pytest.raises(IntegrityError), transaction.atomic():
        StaffProfile.objects.create(user=u, role="god")


def test_x_real_ip_is_ignored_unless_behind_a_trusted_proxy(settings):
    from apps.accounts.net import client_ip

    r = RequestFactory().get("/", HTTP_X_REAL_IP="6.6.6.6", REMOTE_ADDR="10.0.0.2")
    settings.TRUST_X_REAL_IP = False
    assert client_ip(r) == "10.0.0.2"
    settings.TRUST_X_REAL_IP = True
    assert client_ip(r) == "6.6.6.6"
