"""One function per internal endpoint the panel uses."""

from .base import call

# --- orders ---------------------------------------------------------------


def order_stats(since=None):
    return call("orders", "GET", "/internal/v1/orders-stats", params={"since": since})


def list_orders(*, status=None, stuck=None, held=None, order_no=None, user_id=None, cursor=None, limit=25):
    return call(
        "orders",
        "GET",
        "/internal/v1/orders",
        params={
            "status": status,
            "stuck": "true" if stuck else None,
            "held": "true" if held else None,
            "order_no": order_no,
            "user_id": user_id,
            "cursor": cursor,
            "limit": limit,
        },
    )


def get_order(order_id):
    return call("orders", "GET", f"/internal/v1/orders/{order_id}")


def order_timeline(order_id):
    return call("orders", "GET", f"/internal/v1/orders/{order_id}/timeline")


ORDER_ACTIONS = {
    "cancel": "/cancel",
    "retry": "/retry",
    "refund": "/refund",
    "refund_approve": "/refund/approve",
    "refund_reject": "/refund/reject",
    "release": "/hold/release",
    "release_approve": "/hold/release/approve",
    "release_reject": "/hold/release/reject",
}


def order_action(order_id, action, *, admin_id, reason, admin_ip, idempotency_key):
    return call(
        "orders",
        "POST",
        f"/internal/v1/orders/{order_id}{ORDER_ACTIONS[action]}",
        json={"admin_id": admin_id, "reason": reason},
        admin_ip=admin_ip,
        idempotency_key=idempotency_key if action != "cancel" else "",
    )


def list_approvals(*, status=None, kind=None, order_id=None, cursor=None, limit=50):
    return call(
        "orders",
        "GET",
        "/internal/v1/approvals",
        params={"status": status, "kind": kind, "order_id": order_id, "cursor": cursor, "limit": limit},
    )


def order_audit(*, target_type=None, target_id=None, limit=100):
    return call("orders", "GET", "/internal/v1/audit", params={"target_type": target_type, "target_id": target_id, "limit": limit})


def order_audit_verify():
    return call("orders", "GET", "/internal/v1/audit/verify")


def list_blocks(limit=100):
    return call("orders", "GET", "/internal/v1/risk/blocks", params={"limit": limit})


def risk_events(limit=100):
    return call("orders", "GET", "/internal/v1/risk/events", params={"limit": limit})


def block(*, kind, value, reason, admin_id, admin_ip, unblock=False, expires_at=None):
    body = {"kind": kind, "value": value, "reason": reason, "admin_id": admin_id}
    if expires_at and not unblock:
        body["expires_at"] = expires_at
    path = "/internal/v1/risk/blocks/unblock" if unblock else "/internal/v1/risk/blocks"
    return call("orders", "POST", path, json=body, admin_ip=admin_ip)


def reconciliation_runs():
    return call("orders", "GET", "/internal/v1/orders-reconciliation/runs")


# --- payments --------------------------------------------------------------


def list_payments(*, created_from, created_to, cursor=None, limit=100):
    return call(
        "payments",
        "GET",
        "/internal/v1/payments",
        params={"created_from": created_from, "created_to": created_to, "cursor": cursor, "limit": limit},
    )


def get_payment(payment_id):
    return call("payments", "GET", f"/internal/v1/payments/{payment_id}")


# --- providers -------------------------------------------------------------


def providers_health():
    return call("providers", "GET", "/internal/v1/providers/health")


def provider_order(request_id):
    return call("providers", "GET", f"/internal/v1/providers/orders/{request_id}")


# --- notifications ---------------------------------------------------------


def notifications(*, order_id=None, user_id=None, limit=50):
    return call("notifications", "GET", "/internal/v1/notifications", params={"order_id": order_id, "user_id": user_id, "limit": limit})


# --- pricing ---------------------------------------------------------------


def rates():
    return call("pricing", "GET", "/api/v1/pricing/rates")


def rules():
    return call("pricing", "GET", "/internal/v1/pricing/rules")


def list_changes(*, status=None, kind=None, cursor=None, limit=50):
    return call("pricing", "GET", "/internal/v1/pricing/changes", params={"status": status, "kind": kind, "cursor": cursor, "limit": limit})


def get_change(change_id):
    return call("pricing", "GET", f"/internal/v1/pricing/changes/{change_id}")


def request_change(body):
    return call("pricing", "POST", "/internal/v1/pricing/changes", json=body)


def decide_change(change_id, approve: bool, *, admin_id, reason):
    return call(
        "pricing",
        "POST",
        f"/internal/v1/pricing/changes/{change_id}/{'approve' if approve else 'reject'}",
        json={"admin_id": admin_id, "reason": reason},
    )


# --- catalog ---------------------------------------------------------------


def operators():
    return call("catalog", "GET", "/api/v1/catalog/operators", params={"country": "AF"})


def products(operator=None, product_type=None):
    return call("catalog", "GET", "/api/v1/catalog/products", params={"operator": operator, "type": product_type})


def get_product(product_id):
    return call("catalog", "GET", f"/internal/v1/catalog/products/{product_id}")


def update_product(product_id, body):
    return call("catalog", "PUT", f"/internal/v1/catalog/products/{product_id}", json=body)


# --- users -----------------------------------------------------------------


def users(*, phone=None, cursor=None, limit=25):
    return call("identity", "GET", "/internal/v1/users", params={"phone": phone, "cursor": cursor, "limit": limit})


def get_user(user_id):
    return call("identity", "GET", f"/internal/v1/users/{user_id}")
