"""Panel pages. Every read and change goes through a Go service's internal
API; the panel's own database holds only staff, 2FA and its audit log.

Each change is audited here (who, role, IP, before/after, outcome) and, for
order actions, again in order-service's own hash-chained log."""

import logging
from datetime import UTC, datetime, timedelta

from django.conf import settings
from django.contrib import messages
from django.http import Http404, JsonResponse
from django.shortcuts import redirect, render
from django.views.decorators.http import require_GET, require_POST

from apps.accounts.models import verify_chain
from apps.accounts.net import client_ip
from apps.accounts.roles import allowed
from clients import api
from clients.base import ApiError
from services import audit, people
from services.masking import phone_for
from services.permissions import require

from .forms import ActionForm, BlockForm, DecisionForm, FxChangeForm, ProductForm, RuleChangeForm

log = logging.getLogger(__name__)

STATUSES = [
    "Created",
    "AwaitingPayment",
    "Paid",
    "Processing",
    "Completed",
    "Cancelled",
    "PaymentFailed",
    "SupplierFailed",
    "RefundPending",
    "Refunded",
]

# order action -> (permission, audit action)
ORDER_ACTIONS = {
    "cancel": ("orders.cancel", "order.cancel"),
    "retry": ("orders.retry", "order.retry"),
    "refund": ("orders.request_refund", "order.refund_requested"),
    "refund_approve": ("orders.decide_refund", "order.refund_approved"),
    "refund_reject": ("orders.decide_refund", "order.refund_rejected"),
    "release": ("orders.request_release", "order.release_requested"),
    "release_approve": ("orders.decide_release", "order.release_approved"),
    "release_reject": ("orders.decide_release", "order.release_rejected"),
}


def _fetch(request, fn, *args, default=None, **kwargs):
    """Calls a service; on failure shows the reason and returns default."""
    try:
        return fn(*args, **kwargs)
    except ApiError as e:
        messages.error(request, f"{e.code}: {e.message}")
        return default


def _role(request):
    return request.staff.role


def _mask_order(role, o: dict) -> dict:
    o = dict(o)
    o["recipient_display"] = phone_for(role, o.get("recipient_msisdn"))
    o.pop("recipient_msisdn", None)
    return o


@require_GET
def healthz(request):
    return JsonResponse({"status": "ok"})


@require("dashboard.view")
def dashboard(request):
    role = _role(request)
    stats = _fetch(request, api.order_stats, default=None)
    health = _fetch(request, api.providers_health, default={"items": []}) if allowed(role, "providers.view") else None
    pending_changes = None
    if allowed(role, "pricing.view"):
        ch = _fetch(request, api.list_changes, status="pending", default={"items": []})
        pending_changes = ch["items"] if ch else []
    return render(
        request,
        "panel/dashboard.html",
        {
            "stats": stats,
            "health": health,
            "pending_changes": pending_changes,
            "staffing": people.staffing_warnings() if allowed(role, "people.manage") else [],
        },
    )


@require("orders.view")
def orders(request):
    role = _role(request)
    q = request.GET
    page = _fetch(
        request,
        api.list_orders,
        status=q.get("status") if q.get("status") in STATUSES else None,
        stuck=q.get("stuck") == "1",
        held=q.get("held") == "1",
        order_no=q.get("q", "").strip()[:40] or None,
        user_id=q.get("user_id") or None,
        cursor=q.get("cursor") or None,
        default={"items": []},
    )
    items = [_mask_order(role, o) for o in page.get("items", [])]
    return render(request, "panel/orders.html", {"items": items, "next_cursor": page.get("next_cursor"), "statuses": STATUSES, "q": q})


HELD_PAYMENT_REVIEW = "payment_needs_review"


def _available_actions(role, order: dict, pending: list[dict], username: str) -> list[dict]:
    """Buttons that make sense for this order and role. The services decide
    for real; this only avoids offering what would be refused."""
    st = order["status"]
    review = order.get("review") or {}
    held = bool(review.get("held_reason"))
    pend = {a["kind"]: a for a in pending}
    out = []

    def add(action, label, danger=False):
        perm, _ = ORDER_ACTIONS[action]
        if allowed(role, perm):
            out.append({"action": action, "label": label, "danger": danger})

    held_payment = review.get("held_reason") == HELD_PAYMENT_REVIEW
    if st in ("Created", "AwaitingPayment") and not held:
        add("cancel", "لغو سفارش", True)
    if st == "SupplierFailed" and not held and "refund" not in pend:
        add("retry", "ارسال دوباره به تأمین‌کننده")
        add("refund", "درخواست بازپرداخت")
    if held_payment and "refund" not in pend:
        # The bank captured another amount: the only way out is a two-person
        # refund of what it captured (never a top-up, never a plain release).
        add("refund", "درخواست بازگرداندن مبلغ برداشت‌شده (دونفره)")
    elif held and "release_hold" not in pend:
        add("release", "درخواست آزادسازی سفارش نگه‌داشته‌شده")
    for kind, approve, reject in (("refund", "refund_approve", "refund_reject"), ("release_hold", "release_approve", "release_reject")):
        a = pend.get(kind)
        if a and a["requested_by"].lower() != username.lower():
            add(approve, "تأیید (نفر دوم)")
            add(reject, "رد درخواست", True)
    return out


@require("orders.view")
def order_detail(request, order_id):
    role = _role(request)
    order_id = str(order_id)
    order = _fetch(request, api.get_order, order_id)
    if order is None:
        raise Http404
    timeline = _fetch(request, api.order_timeline, order_id, default={"entries": []})
    notifications = _fetch(request, api.notifications, order_id=order_id, default={"items": []})
    approvals = []
    if allowed(role, "approvals.view"):
        approvals = (_fetch(request, api.list_approvals, order_id=order_id, default={"items": []}) or {}).get("items", [])
    payment = None
    if allowed(role, "payments.view") and order.get("payment_id"):
        payment = _fetch(request, api.get_payment, order["payment_id"])
    service_audit = []
    if allowed(role, "audit.view"):
        service_audit = (_fetch(request, api.order_audit, target_type="order", target_id=str(order_id), default={"items": []}) or {}).get(
            "items", []
        )
    pending = [a for a in approvals if a["status"] == "pending"]
    return render(
        request,
        "panel/order_detail.html",
        {
            "order": _mask_order(role, order),
            "timeline": timeline,
            "notifications": notifications.get("items", []),
            "approvals": approvals,
            "payment": payment,
            "service_audit": service_audit,
            "actions": _available_actions(role, order, pending, request.user.username),
            "form": ActionForm.fresh(),
        },
    )


@require_POST
def order_action(request, order_id, action):
    if action not in ORDER_ACTIONS:
        raise Http404
    perm, audit_action = ORDER_ACTIONS[action]
    return require(perm)(_order_action)(request, order_id, action, audit_action)


def _order_action(request, order_id, action, audit_action):
    order_id = str(order_id)
    form = ActionForm(request.POST)
    if not form.is_valid():
        messages.error(request, "دلیل لازم است (حداقل ۳ نویسه).")
        return redirect("order_detail", order_id=order_id)
    before = _fetch(request, api.get_order, order_id)
    if before is None:
        raise Http404
    try:
        res = api.order_action(
            order_id,
            action,
            admin_id=request.user.username,
            reason=form.cleaned_data["reason"],
            admin_ip=client_ip(request),
            idempotency_key=str(form.cleaned_data["idempotency_key"]),
        )
    except ApiError as e:
        audit.record(
            request,
            audit_action,
            outcome="failed",
            target_type="order",
            target_id=order_id,
            before={"status": before["status"]},
            after={"error": e.code},
        )
        messages.error(request, f"انجام نشد — {e.code}: {e.message}")
        return redirect("order_detail", order_id=order_id)
    after_status = (res.get("order") or res).get("status") if isinstance(res, dict) else None
    audit.record(
        request,
        audit_action,
        target_type="order",
        target_id=order_id,
        before={"status": before["status"]},
        after={"status": after_status, "reason": form.cleaned_data["reason"]},
    )
    messages.success(
        request,
        "انجام شد."
        if not action.startswith(("refund", "release")) or action.endswith(("approve", "reject"))
        else "درخواست ثبت شد؛ منتظر تأیید نفر دوم.",
    )
    return redirect("order_detail", order_id=order_id)


@require("approvals.view")
def approvals(request):
    role = _role(request)
    order_reqs = (_fetch(request, api.list_approvals, status="pending", default={"items": []}) or {}).get("items", [])
    pricing_reqs = []
    if allowed(role, "pricing.view"):
        pricing_reqs = (_fetch(request, api.list_changes, status="pending", default={"items": []}) or {}).get("items", [])
    return render(request, "panel/approvals.html", {"order_reqs": order_reqs, "pricing_reqs": pricing_reqs})


@require("payments.view")
def payments(request):
    now = datetime.now(UTC)
    days = min(max(int(request.GET.get("days", "1") or 1), 1), 31) if request.GET.get("days", "1").isdigit() else 1
    page = _fetch(
        request,
        api.list_payments,
        created_from=(now - timedelta(days=days)).strftime("%Y-%m-%dT%H:%M:%SZ"),
        created_to=now.strftime("%Y-%m-%dT%H:%M:%SZ"),
        cursor=request.GET.get("cursor") or None,
        default={"items": []},
    )
    items = sorted(page.get("items", []), key=lambda p: p["created_at"], reverse=True)
    return render(request, "panel/payments.html", {"items": items, "next_cursor": page.get("next_cursor"), "days": days})


@require("pricing.view")
def pricing(request):
    role = _role(request)
    ctx = {
        "rates": (_fetch(request, api.rates, default={"items": []}) or {}).get("items", []),
        "rules": (_fetch(request, api.rules, default={"items": []}) or {}).get("items", []),
        "changes": (_fetch(request, api.list_changes, default={"items": []}) or {}).get("items", []),
        "fx_form": FxChangeForm() if allowed(role, "pricing.request") else None,
        "rule_form": RuleChangeForm() if allowed(role, "pricing.request") else None,
        "afn_source": settings.FX_AFN_SOURCE,
        "ref_source": settings.FX_REFERENCE_SOURCE,
        "pay_currency_name": settings.PAY_CURRENCY_NAME,
        "ref_name": settings.FX_REFERENCE_NAME,
    }
    return render(request, "panel/pricing.html", ctx)


@require_POST
@require("pricing.request")
def pricing_request(request, kind):
    if kind == "fx_rate":
        form = FxChangeForm(request.POST)
        body = form.is_valid() and {"kind": "fx_rate", "fx_rate": form.payload(settings.FX_AFN_SOURCE, settings.FX_REFERENCE_SOURCE)}
    elif kind == "pricing_rule":
        form = RuleChangeForm(request.POST)
        body = form.is_valid() and {"kind": "pricing_rule", "rule": form.payload()}
    else:
        raise Http404
    if not body:
        return render(request, "panel/pricing_form_errors.html", {"form": form}, status=400)
    body.update(admin_id=request.user.username, reason=form.cleaned_data["reason"])
    try:
        res = api.request_change(body)
    except ApiError as e:
        audit.record(
            request,
            f"pricing.{kind}.requested",
            outcome="failed",
            target_type="pricing_change",
            after={"error": e.code, "details": e.details},
        )
        messages.error(request, f"ثبت نشد — {e.code}: {e.message} {e.details or ''}")
        return redirect("pricing")
    audit.record(
        request,
        f"pricing.{kind}.requested",
        target_type="pricing_change",
        target_id=res["id"],
        after={"payload": body[kind if kind == "fx_rate" else "rule"], "result": res.get("result"), "flagged": res.get("flagged")},
    )
    if res.get("flagged"):
        messages.warning(request, f"اختلاف دو منبع {settings.PAY_CURRENCY_NAME} از آستانه بیشتر است؛ درخواست با علامت هشدار ثبت شد.")
    messages.success(request, "درخواست ثبت شد؛ تا تأیید نفر دوم (مالی) اعمال نمی‌شود.")
    return redirect("pricing")


@require_POST
@require("pricing.decide")
def pricing_decide(request, change_id, decision):
    if decision not in ("approve", "reject"):
        raise Http404
    form = DecisionForm(request.POST)
    reason = form.cleaned_data.get("reason", "") if form.is_valid() else ""
    try:
        res = api.decide_change(change_id, decision == "approve", admin_id=request.user.username, reason=reason)
    except ApiError as e:
        audit.record(
            request,
            f"pricing.change.{decision}",
            outcome="failed",
            target_type="pricing_change",
            target_id=change_id,
            after={"error": e.code},
        )
        messages.error(request, f"انجام نشد — {e.code}: {e.message}")
        return redirect("pricing")
    audit.record(
        request,
        f"pricing.change.{decision}",
        target_type="pricing_change",
        target_id=change_id,
        before={"status": "pending"},
        after={"status": res.get("status"), "applied_id": res.get("applied_id")},
    )
    messages.success(request, "تأیید و اعمال شد." if decision == "approve" else "رد شد.")
    return redirect("pricing")


@require("catalog.view")
def catalog(request):
    ops = (_fetch(request, api.operators, default={"items": []}) or {}).get("items", [])
    prods = (_fetch(request, api.products, operator=request.GET.get("operator") or None, default={"items": []}) or {}).get("items", [])
    return render(request, "panel/catalog.html", {"operators": ops, "products": prods})


PRODUCT_KEYS = (
    "code",
    "category_id",
    "operator_id",
    "type",
    "face_value",
    "data_mb",
    "validity_days",
    "attributes",
    "name_fa",
    "name_prs",
    "name_ps",
    "name_en",
    "status",
)


@require("catalog.edit")
def product_edit(request, product_id):
    product = _fetch(request, api.get_product, product_id)
    if product is None:
        raise Http404
    form = ProductForm(request.POST or None, initial=product)
    if request.method == "POST" and form.is_valid():
        body = {k: product.get(k) for k in PRODUCT_KEYS if product.get(k) is not None}
        body.update(form.cleaned_data)
        try:
            res = api.update_product(product_id, body)
        except ApiError as e:
            messages.error(request, f"ذخیره نشد — {e.code}: {e.message}")
        else:
            audit.record(
                request,
                "catalog.product.updated",
                target_type="product",
                target_id=product_id,
                before={k: product.get(k) for k in form.fields},
                after={k: res.get(k) for k in form.fields},
            )
            messages.success(request, "ذخیره شد.")
            return redirect("catalog")
    return render(request, "panel/product_edit.html", {"product": product, "form": form})


@require("providers.view")
def providers(request):
    health = (_fetch(request, api.providers_health, default={"items": []}) or {}).get("items", [])
    return render(request, "panel/providers.html", {"items": health})


@require("users.view")
def users(request):
    role = _role(request)
    page = _fetch(
        request,
        api.users,
        phone=request.GET.get("phone", "").strip() or None,
        cursor=request.GET.get("cursor") or None,
        default={"items": []},
    ) or {"items": []}
    items = [dict(u, phone=phone_for(role, u.get("phone"))) for u in page.get("items", [])]
    return render(request, "panel/users.html", {"items": items, "next_cursor": page.get("next_cursor")})


@require("risk.view")
def risk(request):
    role = _role(request)
    blocks = (_fetch(request, api.list_blocks, default={"items": []}) or {}).get("items", [])
    events = (_fetch(request, api.risk_events, default={"items": []}) or {}).get("items", [])
    for b in blocks:
        if b["kind"] == "msisdn":
            b["value"] = phone_for(role, b["value"])
    for e in events:
        e["recipient_msisdn"] = phone_for(role, e.get("recipient_msisdn"))
    return render(
        request, "panel/risk.html", {"blocks": blocks, "events": events, "form": BlockForm() if allowed(role, "risk.block") else None}
    )


@require_POST
@require("risk.block")
def risk_block(request):
    from .forms import to_utc

    form = BlockForm(request.POST)
    if not form.is_valid():
        messages.error(request, "فرم کامل نیست.")
        return redirect("risk")
    d = form.cleaned_data
    action = "risk.unblock" if d["unblock"] else "risk.block"
    try:
        api.block(
            kind=d["kind"],
            value=d["value"].strip(),
            reason=d["reason"],
            admin_id=request.user.username,
            admin_ip=client_ip(request),
            unblock=d["unblock"],
            expires_at=to_utc(d.get("expires_at")),
        )
    except ApiError as e:
        audit.record(request, action, outcome="failed", target_type=d["kind"], target_id=d["value"], after={"error": e.code})
        messages.error(request, f"انجام نشد — {e.code}: {e.message}")
        return redirect("risk")
    audit.record(request, action, target_type=d["kind"], target_id=d["value"], after={"reason": d["reason"]})
    messages.success(request, "ثبت شد.")
    return redirect("risk")


@require("audit.view")
def audit_log(request):
    from apps.accounts.models import AuditLog

    entries = AuditLog.objects.all()[:200]
    chain = verify_chain() if request.GET.get("verify") else None
    service_chain = _fetch(request, api.order_audit_verify) if request.GET.get("verify") else None
    return render(request, "panel/audit.html", {"entries": entries, "chain": chain, "service_chain": service_chain})
