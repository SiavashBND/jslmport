"""Least privilege: every page and action against all five roles."""

import pytest

from apps.accounts.roles import FINANCE, OPERATIONS, PERMISSIONS, ROLES, SUPERADMIN, SUPPORT, VIEWER, allowed

from .conftest import ORDER_ID, make_staff, signed_in

pytestmark = pytest.mark.django_db

PAGES = {
    "/": "dashboard.view",
    "/orders/": "orders.view",
    f"/orders/{ORDER_ID}/": "orders.view",
    "/approvals/": "approvals.view",
    "/payments/": "payments.view",
    "/pricing/": "pricing.view",
    "/catalog/": "catalog.view",
    "/providers/": "providers.view",
    "/users/": "users.view",
    "/risk/": "risk.view",
    "/audit/": "audit.view",
    "/people/": "people.manage",
}


@pytest.mark.parametrize("role", list(ROLES))
@pytest.mark.parametrize("url,perm", list(PAGES.items()))
def test_pages_follow_the_role_matrix(fake_api, role, url, perm):
    c = signed_in(make_staff("p_" + role, role))
    r = c.get(url)
    assert r.status_code == (200 if allowed(role, perm) else 403), (role, url, r.status_code)


def test_matrix_matches_the_decisions():
    # support: status and SMS only, no money, no full phone numbers
    assert not any(
        allowed(SUPPORT, p)
        for p in PERMISSIONS
        if p.startswith(("payments", "pricing", "orders.request", "orders.decide", "orders.retry", "risk.block"))
    )
    # viewer: sees everything incl. the audit log, changes nothing
    changing = [p for p in PERMISSIONS if not p.endswith(".view") and p not in ("users.view_full_phone",)]
    assert not any(allowed(VIEWER, p) for p in changing)
    assert allowed(VIEWER, "audit.view")
    # operations: no rates or financial settings, no approvals of money
    assert not allowed(OPERATIONS, "pricing.view") and not allowed(OPERATIONS, "orders.decide_refund")
    assert allowed(OPERATIONS, "orders.retry") and allowed(OPERATIONS, "orders.request_refund")
    # finance approves refunds, releases and rate/margin changes, but cannot retry or manage people
    for p in ("orders.decide_refund", "orders.decide_release", "pricing.decide", "pricing.request"):
        assert allowed(FINANCE, p)
    assert not allowed(FINANCE, "orders.retry") and not allowed(FINANCE, "people.manage")
    # only the superadmin manages people and settings
    assert [r for r in ROLES if allowed(r, "people.manage")] == [SUPERADMIN]


@pytest.mark.parametrize("role", list(ROLES))
@pytest.mark.parametrize(
    "action,perm",
    [
        ("cancel", "orders.cancel"),
        ("retry", "orders.retry"),
        ("refund", "orders.request_refund"),
        ("refund_approve", "orders.decide_refund"),
        ("release", "orders.request_release"),
        ("release_approve", "orders.decide_release"),
        ("release_reject", "orders.decide_release"),
    ],
)
def test_order_actions_follow_the_role_matrix(fake_api, role, action, perm):
    c = signed_in(make_staff("a_" + role, role))
    r = c.post(
        f"/orders/{ORDER_ID}/{action}/", {"reason": "checked with the supplier", "idempotency_key": "3f0d8d7e-0000-4000-8000-000000000001"}
    )
    if allowed(role, perm):
        assert r.status_code == 302 and fake_api.called("order_action")
    else:
        assert r.status_code == 403 and not fake_api.called("order_action")


def test_denied_attempts_are_audited(fake_api):
    from apps.accounts.models import AuditLog

    c = signed_in(make_staff("sup", SUPPORT))
    c.post(f"/orders/{ORDER_ID}/refund/", {"reason": "please refund", "idempotency_key": "3f0d8d7e-0000-4000-8000-000000000001"})
    e = AuditLog.objects.order_by("-id").first()
    assert (e.actor, e.action, e.outcome, e.target_id) == ("sup", "access.denied", "denied", "orders.request_refund")


@pytest.mark.parametrize("role", list(ROLES))
def test_pricing_and_people_writes_follow_the_matrix(fake_api, role):
    c = signed_in(make_staff("w_" + role, role))
    r = c.post("/pricing/changes/11111111-1111-4111-8111-111111111111/approve/", {"reason": "ok"})
    assert r.status_code == (302 if allowed(role, "pricing.decide") else 403)
    r = c.post("/people/", {"username": "newperson", "full_name": "x", "role": "support", "password": "Another-Strong-Pass-77"})
    assert r.status_code in ((200, 302) if allowed(role, "people.manage") else (403,))
