#!/usr/bin/env python3
"""Live smoke test of the admin panel against the running stack.

Goes through the real sign-in (password + 2FA enrolment), creates one person
per role for this run, and checks least privilege, phone masking, the
two-person rule on a real pricing change and on a real held payment (a
buyer pays on the simulated bank page, the bank captures another amount:
operations asks for the refund, finance approves it), and both audit chains. Dev only: the superadmin's 2FA secret is
kept in infrastructure/secrets/ (gitignored) so the test can sign in again.

Needs: requests, pyotp.  ADMIN_URL (default http://localhost:8000)."""

import os
import re
import secrets
import sys
import time
from http.cookiejar import DefaultCookiePolicy
from pathlib import Path
from urllib.parse import urlparse

import pyotp
import requests

BASE = os.environ.get("ADMIN_URL", "http://localhost:8000")
ROOT = Path(__file__).resolve().parent.parent
SECRETS = ROOT / "infrastructure" / "secrets"
RUN = secrets.token_hex(3)
failures = 0

if urlparse(BASE).hostname in ("localhost", "127.0.0.1"):
    # Like browsers, send Secure cookies to http://localhost (the panel runs with
    # prod settings, so its cookies are Secure). Anywhere else, HTTPS is required.
    DefaultCookiePolicy.return_ok_secure = lambda self, cookie, request: True


def check(name, ok, detail=""):
    global failures
    print(("  ok   " if ok else "  FAIL ") + name + (f" — {detail}" if detail and not ok else ""))
    if not ok:
        failures += 1


def csrf(html):
    m = re.search(r'name="csrfmiddlewaretoken" value="([^"]+)"', html)
    return m.group(1) if m else ""


class Person:
    def __init__(self, username, password, totp_secret=None):
        self.username, self.password, self.totp_secret = username, password, totp_secret
        self.s = requests.Session()
        self.s.headers["Referer"] = BASE + "/"

    def post(self, path, data, page=None):
        html = self.s.get(BASE + (page or path)).text
        return self.s.post(BASE + path, data=dict(data, csrfmiddlewaretoken=csrf(html)), allow_redirects=False)

    def code(self):
        # never reuse the code of the current 30 s step (anti-replay): wait for a fresh one
        totp = pyotp.TOTP(self.totp_secret)
        step = int(time.time() // 30)
        if getattr(self, "_last_step", None) == step:
            time.sleep(30 - time.time() % 30 + 1)
        self._last_step = int(time.time() // 30)
        return totp.now()

    def sign_in(self):
        r = self.post("/login/", {"username": self.username, "password": self.password})
        loc = r.headers.get("Location", "")
        if loc == "/2fa/setup/":
            html = self.s.get(BASE + "/2fa/setup/").text
            self.totp_secret = re.search(r'<span class="ltr">([A-Z2-7]{16,})</span>', html).group(1)
            r = self.post("/2fa/setup/", {"code": self.code()})
        elif loc == "/2fa/verify/":
            r = self.post("/2fa/verify/", {"code": self.code()})
        else:
            return False
        return r.status_code == 302 and self.s.get(BASE + "/").status_code == 200

    def get(self, path):
        return self.s.get(BASE + path, allow_redirects=False)


def main():
    print(f"admin panel smoke (run {RUN}) against {BASE}")
    check("healthz", requests.get(BASE + "/healthz", timeout=5).json() == {"status": "ok"})
    check("pages need sign-in", requests.get(BASE + "/orders/", allow_redirects=False, timeout=10).status_code == 302)

    # superadmin (bootstrap); keep its 2FA secret for later runs (dev only)
    totp_file = SECRETS / "admin-superadmin-totp"
    root = Person(
        "superadmin",
        (SECRETS / "admin-bootstrap-password").read_text().strip(),
        totp_file.read_text().strip() if totp_file.exists() else None,
    )
    half = Person(root.username, root.password)
    r = half.post("/login/", {"username": root.username, "password": root.password})
    check("password alone opens nothing", half.get("/orders/").status_code == 302 and r.status_code == 302)
    check("superadmin signs in with 2FA", root.sign_in())
    if root.totp_secret and not totp_file.exists():
        totp_file.write_text(root.totp_secret)
        totp_file.chmod(0o600)

    people = {}
    for role in ("operations", "finance", "finance", "support", "viewer"):
        name = f"smk{RUN}{role[:3]}{sum(1 for p in people if p.startswith(role))}"
        pw = "Smk-" + secrets.token_urlsafe(12)
        r = root.post("/people/", {"username": name, "full_name": f"smoke {role}", "role": role, "password": pw})
        p = Person(name, pw)
        check(f"create {role} {name}", r.status_code == 302 and p.sign_in(), str(r.status_code))
        people[f"{role}{sum(1 for k in people if k.startswith(role))}"] = p
    ops, fin1, fin2, sup, view = (people[k] for k in ("operations0", "finance0", "finance1", "support0", "viewer0"))

    # least privilege
    check("operations cannot open pricing", ops.get("/pricing/").status_code == 403)
    check("support cannot open payments", sup.get("/payments/").status_code == 403)
    check("viewer can read the audit log", view.get("/audit/").status_code == 200)
    check("finance cannot manage people", fin1.get("/people/").status_code == 403)
    check("only superadmin manages people", root.get("/people/").status_code == 200)

    # live data through the internal APIs
    dash = fin1.get("/").text
    check("dashboard shows today's numbers", "سفارش‌های امروز" in dash)
    orders = ops.get("/orders/").text
    ids = re.findall(r'href="/orders/([0-9a-f-]{36})/"', orders)
    check("orders list from order-service", bool(ids) or "سفارشی پیدا نشد" in orders)
    if ids:
        full = ops.get(f"/orders/{ids[0]}/").text
        masked = sup.get(f"/orders/{ids[0]}/").text
        check("operations sees the full number", bool(re.search(r"\+93\d{9}<", full)))
        check("support sees it masked", "***" in masked and not re.search(r"\+93\d{9}<", masked))
        r = sup.post(
            f"/orders/{ids[0]}/refund/",
            {"reason": "should be refused", "idempotency_key": "6f0e7a7e-0000-4000-8000-000000000001"},
            page=f"/orders/{ids[0]}/",
        )
        check("support cannot request a refund", r.status_code == 403)
    check("provider health from provider-engine", ops.get("/providers/").status_code == 200)
    check("users from identity-service", sup.get("/users/").status_code == 200)

    # two-person rule on a real pricing change (inactive rule for a test operator: no effect on prices)
    now = time.strftime("%Y-%m-%dT%H:%M", time.localtime(time.time() + 3600))
    r = fin1.post(
        "/pricing/request/pricing_rule/",
        {
            "scope": "operator",
            "scope_ref": f"SMOKE{RUN.upper()}",
            "margin_bps": "500",
            "discount_bps": "0",
            "priority": "999",
            "valid_from": now,
            "reason": f"smoke {RUN}",
        },
        page="/pricing/",
    )
    page = fin1.get("/pricing/").text
    m = re.search(r'id="c-([0-9a-f-]{36})"><td>قانون قیمت</td><td>' + fin1.username, page)
    check("finance requests a rule change", r.status_code == 302 and bool(m))
    if m:
        cid = m.group(1)
        row = page[page.index(f'id="c-{cid}"') :][:1500]
        check("requester is not offered the approval", "تأیید و اعمال" not in row.split("</tr>")[0])
        fin1.post(f"/pricing/changes/{cid}/approve/", {"reason": "self"}, page="/pricing/")
        after = fin1.get("/pricing/").text
        check("pricing-service refuses self-approval", "SAME_ADMIN_NOT_ALLOWED" in after or "منتظر نفر دوم" in after)
        r = fin2.post(f"/pricing/changes/{cid}/approve/", {"reason": "checked"}, page="/pricing/")
        row = fin2.get("/pricing/").text
        row = row[row.index(f'id="c-{cid}"') :].split("</tr>")[0]
        check("second finance approver applies it", "تأییدشده" in row and fin2.username in row)

    # a manual rate that differs from Bonbast by more than 2% is flagged
    t = time.strftime("%Y-%m-%dT%H:%M", time.localtime(time.time() - 600))
    until = time.strftime("%Y-%m-%dT%H:%M", time.localtime(time.time() + 86400))
    r = fin1.post(
        "/pricing/request/fx_rate/",
        {
            "afn_rate": "70",
            "afn_observed_at": t,
            "irr_rate": "1100000",
            "irr_source": "sana",
            "irr_observed_at": t,
            "ref_rate": "1030000",
            "ref_observed_at": t,
            "valid_from": now,
            "valid_until": until,
            "reason": f"smoke {RUN}",
        },
        page="/pricing/",
    )
    page = fin2.get("/pricing/").text
    m = re.search(r'id="c-([0-9a-f-]{36})"><td>نرخ ارز</td><td>' + fin1.username, page)
    if m:
        row = page[page.index(f'id="c-{m.group(1)}"') :].split("</tr>")[0]
        check("rate 6.8% off Bonbast is flagged", "بیش از آستانه" in row)
        fin2.post(f"/pricing/changes/{m.group(1)}/reject/", {"reason": "too far from bonbast"}, page="/pricing/")
        row = fin2.get("/pricing/").text
        check("second person rejects it", "ردشده" in row[row.index(f'id="c-{m.group(1)}"') :].split("</tr>")[0])
    else:
        check("flagged rate request recorded", False, "a rate change may already be waiting")

    # a payment the bank captured with another amount (simulated bank): the
    # order is held at once; operations asks for the refund in the panel and
    # finance approves it; never the same person, never a top-up.
    held_payment_flow(ops, fin1, fin2)

    # audit
    a = view.get("/audit/?verify=1").text
    check("panel audit chain intact", "زنجیره سالم است" in a)
    check("order-service audit chain intact", "سرویس سفارش" in a and "شکسته" not in a)
    check("denied attempts are in the panel log", "access.denied" in a)

    print("PASS" if not failures else f"{failures} FAILED")
    return 1 if failures else 0


def key_of(page):
    m = re.search(r'name="idempotency_key" value="([^"]+)"', page)
    return m.group(1) if m else ""


def buyer_order_with_wrong_amount():
    """A new buyer orders a top-up and pays on the simulated bank page with
    the button that makes the bank capture 1,000 toman less. Returns the order id."""
    gw = os.environ.get("GW", "http://localhost:8080")
    identity = os.environ.get("IDENTITY", "http://localhost:8101")
    phone = "+98912" + "".join(secrets.choice("0123456789") for _ in range(7))
    requests.post(identity + "/api/v1/auth/otp/request", json={"phone": phone}, timeout=10).raise_for_status()
    text = requests.get(identity + "/internal/v1/dev/sms/last", params={"phone": phone}, timeout=10).json()["text"]
    code = re.search(r"\d{6}", text).group(0)
    tok = requests.post(
        identity + "/api/v1/auth/otp/verify",
        json={"phone": phone, "code": code, "device": {"device_id": "smoke-" + RUN, "platform": "web"}},
        timeout=10,
    ).json()["access_token"]
    h = {"Authorization": "Bearer " + tok}
    msisdn = "+9379" + "".join(secrets.choice("0123456789") for _ in range(3)) + "5555"
    op = requests.get(gw + "/api/v1/catalog/operators/detect", params={"msisdn": msisdn}, timeout=10).json()["code"]
    product = requests.get(gw + "/api/v1/catalog/products", params={"operator": op, "type": "airtime", "limit": 100}, timeout=10).json()[
        "items"
    ][0]["id"]
    quote = requests.post(gw + "/api/v1/pricing/quote", json={"product_id": product, "pay_currency": "IRR"}, headers=h, timeout=10).json()[
        "id"
    ]
    order = requests.post(
        gw + "/api/v1/orders",
        json={"quote_id": quote, "recipient_msisdn": msisdn},
        headers=dict(h, **{"Idempotency-Key": "smoke-" + secrets.token_hex(8)}),
        timeout=10,
    ).json()["id"]
    redirect = requests.post(gw + f"/api/v1/orders/{order}/pay", headers=dict(h, **{"Idempotency-Key": "pay-" + order}), timeout=10).json()[
        "redirect_url"
    ]
    bank = requests.post(redirect, data={"action": "pay_wrong_amount"}, allow_redirects=False, timeout=10)
    requests.get(bank.headers["Location"], allow_redirects=False, timeout=10)  # the browser returns to the shop
    return order


def held_payment_flow(ops, fin1, fin2):
    try:
        oid = buyer_order_with_wrong_amount()
    except (requests.RequestException, KeyError, AttributeError) as e:
        check("buyer order paid with a wrong amount", False, str(e))
        return
    page = ""
    for _ in range(20):
        page = ops.get(f"/orders/{oid}/").text
        if "payment_needs_review" in page:
            break
        time.sleep(1)
    check("held payment shows as held in the panel, with the reason in Persian", "فقط بازگرداندن دونفره" in page)
    check(
        "operations is offered only the refund (no cancel, no release)",
        f"/orders/{oid}/refund/" in page and f"/orders/{oid}/cancel/" not in page and f"/orders/{oid}/release/" not in page,
    )
    r = ops.post(f"/orders/{oid}/release/", {"reason": f"smoke {RUN} release", "idempotency_key": key_of(page)}, page=f"/orders/{oid}/")
    page = ops.get(f"/orders/{oid}/").text
    check("a forced release (crafted POST) creates no release request", "HOLD_NEEDS_REFUND" in page or "release_hold" not in page)
    ops.post(
        f"/orders/{oid}/refund/",
        {"reason": f"smoke {RUN} bank took another amount", "idempotency_key": key_of(page)},
        page=f"/orders/{oid}/",
    )
    page = ops.get(f"/orders/{oid}/").text
    check("the refund request waits for a second person; the requester sees no approve button", "refund_approve" not in page)
    r = ops.post(f"/orders/{oid}/refund_approve/", {"reason": "approving my own", "idempotency_key": key_of(page)}, page=f"/orders/{oid}/")
    check("operations cannot approve (403)", r.status_code == 403)
    page = fin1.get(f"/orders/{oid}/").text
    check("finance sees the approve button", "refund_approve" in page)
    fin1.post(
        f"/orders/{oid}/refund_approve/",
        {"reason": f"smoke {RUN} checked with the bank", "idempotency_key": key_of(page)},
        page=f"/orders/{oid}/",
    )
    page = fin2.get(f"/orders/{oid}/").text
    check(
        "approved by finance: order PaymentFailed, hold lifted",
        "پرداخت ناموفق" in page and "payment_needs_review" not in page.split("اقدام‌ها")[0],
    )
    row = ""
    for _ in range(40):
        rows = [r for r in fin2.get("/payments/").text.split("<tr>") if f"/orders/{oid}/" in r]
        row = rows[0] if rows else ""
        if "بازپرداخت‌شده" in row:
            break
        time.sleep(1)
    check("payments page: the bank refunded what it captured (payment refunded)", "بازپرداخت‌شده" in row, row[:200])
    print(f"  (held-payment order {oid})")


if __name__ == "__main__":
    sys.exit(main())
