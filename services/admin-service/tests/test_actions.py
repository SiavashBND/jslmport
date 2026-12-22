"""Order actions: who acts, from where, exactly once; two-person rules."""

import pytest

from apps.accounts.models import AuditLog
from apps.accounts.roles import FINANCE, OPERATIONS, SUPPORT, VIEWER
from clients.base import ApiError

from .conftest import ORDER_ID, make_staff, signed_in

pytestmark = pytest.mark.django_db
KEY = "3f0d8d7e-0000-4000-8000-0000000000aa"


def test_action_carries_person_ip_and_idempotency_key(fake_api):
    c = signed_in(make_staff("ops1", OPERATIONS))
    r = c.post(f"/orders/{ORDER_ID}/retry/", {"reason": "supplier is back", "idempotency_key": KEY}, HTTP_X_REAL_IP="10.1.2.3")
    assert r.status_code == 302
    ((_, args, kw),) = fake_api.called("order_action")
    assert args == (ORDER_ID, "retry")
    assert kw == {"admin_id": "ops1", "reason": "supplier is back", "admin_ip": "10.1.2.3", "idempotency_key": KEY}
    e = AuditLog.objects.get(action="order.retry")
    assert (e.actor, e.role, e.outcome, e.target_id, e.ip) == ("ops1", OPERATIONS, "ok", ORDER_ID, "10.1.2.3")
    assert e.before == {"status": "SupplierFailed"}


def test_same_page_twice_sends_the_same_key(fake_api):
    c = signed_in(make_staff("ops2", OPERATIONS))
    for _ in range(2):
        c.post(f"/orders/{ORDER_ID}/refund/", {"reason": "supplier failed", "idempotency_key": KEY})
    keys = {kw["idempotency_key"] for _, _, kw in fake_api.called("order_action")}
    assert keys == {KEY}  # order-service answers the second with the first result


def test_action_without_reason_or_key_is_refused(fake_api):
    c = signed_in(make_staff("ops3", OPERATIONS))
    c.post(f"/orders/{ORDER_ID}/retry/", {"reason": "", "idempotency_key": KEY})
    c.post(f"/orders/{ORDER_ID}/retry/", {"reason": "valid reason"})
    assert not fake_api.called("order_action")


def test_requester_is_not_offered_the_approval(fake_api):
    fake_api.approvals = [
        {
            "id": "a1",
            "kind": "refund",
            "order_id": ORDER_ID,
            "requested_by": "fin1",
            "reason": "r",
            "status": "pending",
            "decided_by": None,
            "decision_note": None,
            "created_at": "2026-12-20T08:00:00Z",
            "decided_at": None,
        }
    ]
    page = signed_in(make_staff("fin1", FINANCE)).get(f"/orders/{ORDER_ID}/").content.decode()
    assert "refund_approve" not in page
    page = signed_in(make_staff("fin2", FINANCE)).get(f"/orders/{ORDER_ID}/").content.decode()
    assert "refund_approve" in page


def test_service_refusal_is_shown_and_audited(fake_api):
    fake_api.raise_on["order_action"] = ApiError(403, "SAME_ADMIN_NOT_ALLOWED", "approver must differ")
    c = signed_in(make_staff("fin3", FINANCE))
    r = c.post(f"/orders/{ORDER_ID}/refund_approve/", {"reason": "approving my own", "idempotency_key": KEY}, follow=True)
    assert "SAME_ADMIN_NOT_ALLOWED" in r.content.decode()
    e = AuditLog.objects.get(action="order.refund_approved")
    assert e.outcome == "failed" and e.after == {"error": "SAME_ADMIN_NOT_ALLOWED"}


def test_unknown_action_is_404(fake_api):
    c = signed_in(make_staff("ops4", OPERATIONS))
    assert c.post(f"/orders/{ORDER_ID}/delete/", {"reason": "xxx", "idempotency_key": KEY}).status_code == 404


def test_csrf_is_enforced_on_actions(fake_api):
    from django.test import Client

    s = make_staff("ops5", OPERATIONS)
    c = Client(enforce_csrf_checks=True)
    c.force_login(s.user)
    sess = c.session
    sess["2fa_ok"] = True
    sess.save()
    assert c.post(f"/orders/{ORDER_ID}/retry/", {"reason": "xxx", "idempotency_key": KEY}).status_code == 403
    assert not fake_api.called("order_action")


@pytest.mark.parametrize("role,full", [(OPERATIONS, True), (SUPPORT, False), (VIEWER, False), (FINANCE, False)])
def test_phone_numbers_are_masked_for_roles_that_do_not_need_them(fake_api, role, full):
    c = signed_in(make_staff("m_" + role, role))
    for url in ("/orders/", f"/orders/{ORDER_ID}/", "/users/"):
        page = c.get(url).content.decode()
        assert ("+93701234567" in page or "+989121234567" in page) == full, (role, url)
    if role in (OPERATIONS, VIEWER):
        assert ("+93701234567" in c.get("/risk/").content.decode()) == full


def test_pricing_request_uses_policy_sources(fake_api):
    c = signed_in(make_staff("fin4", FINANCE))
    r = c.post(
        "/pricing/request/fx_rate/",
        {
            "afn_rate": "70",
            "afn_observed_at": "2026-12-20T09:00",
            "irr_rate": "1020000",
            "irr_source": "sana",
            "irr_observed_at": "2026-12-20T09:00",
            "ref_rate": "1030000",
            "ref_observed_at": "2026-12-20T09:05",
            "valid_from": "2026-12-20T10:00",
            "valid_until": "2026-12-21T10:00",
            "reason": "daily update",
            # a tampered form cannot change the policy sources
            "afn_source": "evil",
            "ref_source": "evil",
        },
    )
    assert r.status_code == 302
    ((_, (body,), _),) = fake_api.called("request_change")
    fx = body["fx_rate"]
    assert fx["afn_per_usd"] == {"rate": "70", "source": "dab", "observed_at": "2026-12-20T05:30:00Z"}  # Tehran → UTC
    assert fx["irr_per_usd_reference"]["source"] == "bonbast"
    assert body["admin_id"] == "fin4" and body["kind"] == "fx_rate"
    assert AuditLog.objects.filter(action="pricing.fx_rate.requested", outcome="ok").exists()


def test_bad_rate_is_refused_before_the_service(fake_api):
    c = signed_in(make_staff("fin5", FINANCE))
    r = c.post("/pricing/request/fx_rate/", {"afn_rate": "-1", "reason": "x"})
    assert r.status_code == 400 and not fake_api.called("request_change")


def test_product_english_name_must_fit_one_sms(fake_api):
    from apps.accounts.roles import SUPERADMIN

    c = signed_in(make_staff("su1", SUPERADMIN))
    data = {"name_fa": "a", "name_prs": "b", "name_en": "شارژ", "status": "published"}
    assert c.post("/catalog/products/0b6f7d6e-1a2b-4c3d-8e9f-001122334456/", data).status_code == 200
    data["name_en"] = "X" * 33
    assert c.post("/catalog/products/0b6f7d6e-1a2b-4c3d-8e9f-001122334456/", data).status_code == 200
    assert not fake_api.called("update_product")
    data["name_en"] = "Roshan 100 AFN"
    assert c.post("/catalog/products/0b6f7d6e-1a2b-4c3d-8e9f-001122334456/", data).status_code == 302
    ((_, (_, body), _),) = fake_api.called("update_product")
    assert body["code"] == "ROSHAN-100" and body["name_en"] == "Roshan 100 AFN"


def test_held_payment_offers_only_the_two_person_refund(fake_api):
    """The bank captured another amount: no cancel, no plain release; only a
    refund request, and the explanation is shown in Persian."""
    fake_api.order = {
        **fake_api.order,
        "status": "AwaitingPayment",
        "review": {**fake_api.order["review"], "held_reason": "payment_needs_review", "held_at": "2026-12-22T08:00:00Z"},
    }
    page = signed_in(make_staff("ops9", OPERATIONS)).get(f"/orders/{ORDER_ID}/").content.decode()
    assert 'value="refund"' in page or "/refund/" in page
    assert "/cancel/" not in page and "/release/" not in page
    assert "فقط بازگرداندن دونفره" in page
    # Finance sees no request button (operations asks, finance approves).
    page = signed_in(make_staff("fin9", FINANCE)).get(f"/orders/{ORDER_ID}/").content.decode()
    assert "/refund/" not in page
