import os
import subprocess
import sys
from pathlib import Path

import pytest

from clients import base


class Resp:
    def __init__(self, status, body=None):
        self.status_code, self._body = status, body or {}
        self.content = b"x"
        self.reason = "r"

    def json(self):
        return self._body


class FakeSession:
    def __init__(self, answers):
        self.answers, self.requests = list(answers), []

    def post(self, url, json=None, timeout=None):
        self.requests.append(("POST", url, json, None))
        return Resp(200, {"access_token": f"tok{len(self.requests)}", "expires_in": 300})

    def request(self, method, url, params=None, json=None, headers=None, timeout=None):
        self.requests.append((method, url, json, headers))
        return self.answers.pop(0)


@pytest.fixture
def session(monkeypatch):
    def make(*answers):
        s = FakeSession(answers)
        monkeypatch.setattr(base, "_session", s)
        base.tokens.clear()
        return s

    return make


def test_service_token_is_cached_and_scope_is_admin_only(session):
    s = session(Resp(200, {"a": 1}), Resp(200, {"b": 2}))
    base.call("orders", "GET", "/x")
    base.call("orders", "GET", "/y")
    token_calls = [r for r in s.requests if r[0] == "POST"]
    assert len(token_calls) == 1 and token_calls[0][2]["scope"] == ["admin"]


def test_headers_on_actions(session):
    s = session(Resp(200, {}))
    base.call("orders", "POST", "/a", json={"admin_id": "x"}, admin_ip="10.0.0.1", idempotency_key="k1")
    h = s.requests[-1][3]
    assert h["X-Admin-IP"] == "10.0.0.1" and h["Idempotency-Key"] == "k1" and h["Authorization"].startswith("Bearer ")
    assert h["X-Request-ID"]


def test_expired_token_is_renewed_once(session):
    s = session(Resp(401), Resp(200, {"ok": True}))
    assert base.call("orders", "GET", "/x") == {"ok": True}
    assert len([r for r in s.requests if r[0] == "POST"]) == 2


def test_errors_keep_the_service_code(session):
    session(Resp(409, {"error": {"code": "INVALID_TRANSITION", "message": "no"}}))
    with pytest.raises(base.ApiError) as e:
        base.call("orders", "POST", "/x")
    assert e.value.code == "INVALID_TRANSITION" and e.value.status == 409


ROOT = Path(__file__).resolve().parent.parent


@pytest.mark.parametrize(
    "env,ok",
    [
        ({}, False),
        ({"DJANGO_SECRET_KEY": "short"}, False),
        ({"DJANGO_SECRET_KEY": "k" * 50, "FIELD_ENCRYPTION_KEY": "00" * 32, "SERVICE_CLIENT_SECRET": "s"}, False),
        ({"DJANGO_SECRET_KEY": "k" * 50, "FIELD_ENCRYPTION_KEY": "ab" * 32, "SERVICE_CLIENT_SECRET": ""}, False),
        ({"DJANGO_SECRET_KEY": "k" * 50, "FIELD_ENCRYPTION_KEY": "ab" * 32, "SERVICE_CLIENT_SECRET": "s"}, True),
    ],
)
def test_prod_settings_refuse_weak_secrets(env, ok):
    clean = {k: v for k, v in os.environ.items() if not k.startswith(("DJANGO_", "FIELD_", "SERVICE_"))}
    clean.update(env, DJANGO_SETTINGS_MODULE="config.settings.prod")
    code = "import django; django.setup()"
    r = subprocess.run([sys.executable, "-c", code], cwd=ROOT, env=clean, capture_output=True, text=True, check=False)  # noqa: S603
    assert (r.returncode == 0) == ok, r.stderr[-300:]


def test_log_lines_mask_phone_numbers():
    import logging

    from apps.accounts.logging import JSONFormatter

    rec = logging.LogRecord("x", logging.INFO, "f", 1, "sms to +93701234567 and +989121234567", None, None)
    line = JSONFormatter().format(rec)
    assert "+93701234567" not in line and "+989121234567" not in line and "***4567" in line


def test_fx_form_labels_follow_deployment_settings(settings):
    from apps.panel.forms import FxChangeForm

    f = FxChangeForm()
    assert f.fields["ref_rate"].label == "ریال به ازای هر دلار (بن‌بست، مرجع دوم)"
    settings.PAY_CURRENCY_NAME, settings.FX_REFERENCE_NAME = "یورو", "ECB"
    f = FxChangeForm()
    assert f.fields["irr_rate"].label == "یورو به ازای هر دلار (منبع اصلی)"
    assert f.fields["ref_observed_at"].label == "زمان خواندن ECB"
