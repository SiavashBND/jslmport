import pyotp
import pytest
from django.contrib.auth.models import User
from django.test import Client

from apps.accounts import totp
from apps.accounts.models import StaffProfile

PASSWORD = "Correct-Horse-Battery-9"

ORDER_ID = "0b6f7d6e-1a2b-4c3d-8e9f-001122334455"
ORDER = {
    "id": ORDER_ID,
    "order_no": "ORD-20261220-000123",
    "user_id": "8f3a0000-0000-4000-8000-000000000001",
    "status": "SupplierFailed",
    "product_snapshot": {"name_fa": "شارژ ۱۰۰", "name_en": "Roshan 100 AFN"},
    "price_snapshot": {"fx_rate": "14571.42857143"},
    "recipient_msisdn": "+93701234567",
    "pay_amount": {"amount": 1460000, "currency": "IRR"},
    "payment_id": None,
    "correlation_id": "c-1",
    "under_review": False,
    "review": {
        "held_reason": None,
        "held_at": None,
        "supplier_review": None,
        "supplier_review_at": None,
        "dispatch_attempts": 1,
        "dispatch_error": None,
        "retry_pending": False,
        "retry_count": 0,
    },
    "created_at": "2026-12-20T08:00:00Z",
    "updated_at": "2026-12-20T08:05:00Z",
}


def make_staff(username, role, *, enrolled=True, active=True):
    user = User.objects.create_user(username=username, password=PASSWORD, is_active=active)
    s = StaffProfile.objects.create(user=user, role=role)
    if enrolled:
        s.set_totp_secret(totp.new_secret())
        from django.utils import timezone

        s.totp_confirmed_at = timezone.now()
        s.save()
    return s


def code_for(staff, offset_steps=0):
    import time

    return pyotp.TOTP(staff.totp_secret()).at(time.time() + offset_steps * 30)


def signed_in(staff) -> Client:
    """A client that passed both steps."""
    c = Client()
    c.force_login(staff.user)
    s = c.session
    s["2fa_ok"] = True
    s.save()
    return c


class FakeAPI:
    """Stands in for clients.api; records every call."""

    def __init__(self):
        self.calls = []
        self.order = dict(ORDER)
        self.approvals = []
        self.raise_on = {}

    def _rec(self, name, *a, **kw):
        self.calls.append((name, a, kw))
        if name in self.raise_on:
            raise self.raise_on[name]

    def install(self, monkeypatch):
        from clients import api

        def stub(name, result):
            def f(*a, **kw):
                self._rec(name, *a, **kw)
                return result() if callable(result) else result

            monkeypatch.setattr(api, name, f)

        stub(
            "order_stats",
            {"since": "2026-12-20T00:00:00Z", "by_status": {"Completed": 3}, "total": 4, "held": 0, "stuck": 1, "pending_approvals": 0},
        )
        stub("list_orders", lambda: {"items": [self.order], "next_cursor": None})
        stub("get_order", lambda: self.order)
        stub("order_timeline", {"entries": []})
        stub("notifications", {"items": []})
        stub("list_approvals", lambda: {"items": self.approvals, "next_cursor": None})
        stub("get_payment", None)
        stub("order_audit", {"items": []})
        stub("order_audit_verify", {"entries": 0, "ok": True, "broken_at": None})
        stub("order_action", lambda: self.order)
        stub(
            "list_blocks",
            {
                "items": [
                    {
                        "id": 1,
                        "kind": "msisdn",
                        "value": "+93701234567",
                        "action": "block",
                        "reason": "x",
                        "actor_id": "a",
                        "expires_at": None,
                        "created_at": "2026-12-20T08:00:00Z",
                    }
                ]
            },
        )
        stub("risk_events", {"items": []})
        stub("block", {})
        stub("list_payments", {"items": [], "next_cursor": None})
        stub("providers_health", {"items": []})
        stub("rates", {"items": []})
        stub("rules", {"items": []})
        stub("list_changes", {"items": [], "next_cursor": None})
        stub("request_change", {"id": "11111111-1111-4111-8111-111111111111", "flagged": False, "result": {}})
        stub("decide_change", {"status": "approved", "applied_id": "x"})
        stub("operators", {"items": []})
        stub("products", {"items": []})
        stub(
            "get_product",
            {
                "id": "p",
                "code": "ROSHAN-100",
                "category_id": "c",
                "operator_id": "o",
                "type": "airtime",
                "face_value": {"amount": 10000, "currency": "AFN"},
                "name_fa": "a",
                "name_prs": "b",
                "name_en": "Roshan 100",
                "status": "published",
            },
        )
        stub("update_product", lambda: {"name_en": "Roshan 100 AFN"})
        stub(
            "users",
            {
                "items": [
                    {
                        "id": "u1",
                        "phone": "+989121234567",
                        "status": "active",
                        "country_code": "IR",
                        "language": "fa",
                        "sms_enabled": True,
                        "created_at": "2026-12-20T08:00:00Z",
                    }
                ],
                "next_cursor": None,
            },
        )
        return self

    def called(self, name):
        return [c for c in self.calls if c[0] == name]


@pytest.fixture
def fake_api(monkeypatch):
    return FakeAPI().install(monkeypatch)
