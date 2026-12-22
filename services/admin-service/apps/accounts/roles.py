"""The five panel roles (decision of 2026-12) and what each may do.

Least privilege: a role gets only what its job needs. Two-person rules
(refunds, releasing held orders, manual rates and margins) are enforced by
the Go services as well: the panel only decides who may ask and who may
approve."""

SUPERADMIN = "superadmin"
FINANCE = "finance"
OPERATIONS = "operations"
SUPPORT = "support"
VIEWER = "viewer"

ROLES = {
    SUPERADMIN: "مدیر کل",
    FINANCE: "تأییدکننده مالی",
    OPERATIONS: "عملیات",
    SUPPORT: "پشتیبانی",
    VIEWER: "ناظر فقط‌خواندنی",
}

ALL = frozenset(ROLES)

# permission -> roles that hold it
PERMISSIONS: dict[str, frozenset[str]] = {
    # seeing
    "dashboard.view": ALL,
    "orders.view": ALL,
    "notifications.view": ALL,
    "users.view": ALL,
    "users.view_full_phone": frozenset({SUPERADMIN, OPERATIONS}),
    "payments.view": frozenset({SUPERADMIN, FINANCE, OPERATIONS, VIEWER}),
    "providers.view": frozenset({SUPERADMIN, OPERATIONS, VIEWER}),
    "catalog.view": frozenset({SUPERADMIN, OPERATIONS, VIEWER}),
    "pricing.view": frozenset({SUPERADMIN, FINANCE, VIEWER}),
    "approvals.view": frozenset({SUPERADMIN, FINANCE, OPERATIONS, VIEWER}),
    "audit.view": frozenset({SUPERADMIN, VIEWER}),
    "risk.view": frozenset({SUPERADMIN, OPERATIONS, VIEWER}),
    # operations
    "orders.retry": frozenset({SUPERADMIN, OPERATIONS}),
    "orders.cancel": frozenset({SUPERADMIN, OPERATIONS}),
    "orders.request_refund": frozenset({SUPERADMIN, OPERATIONS}),
    "orders.request_release": frozenset({SUPERADMIN, OPERATIONS}),
    "risk.block": frozenset({SUPERADMIN, OPERATIONS}),
    # money: approvals only by finance (or the superadmin), never the requester
    "orders.decide_refund": frozenset({SUPERADMIN, FINANCE}),
    "orders.decide_release": frozenset({SUPERADMIN, FINANCE}),
    "pricing.request": frozenset({SUPERADMIN, FINANCE}),
    "pricing.decide": frozenset({SUPERADMIN, FINANCE}),
    # settings
    "catalog.edit": frozenset({SUPERADMIN}),
    "people.manage": frozenset({SUPERADMIN}),
}


def allowed(role: str | None, perm: str) -> bool:
    return role is not None and role in PERMISSIONS.get(perm, frozenset())
