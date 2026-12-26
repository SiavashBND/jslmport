from datetime import datetime
from zoneinfo import ZoneInfo

from django import template
from django.conf import settings

register = template.Library()
LOCAL = ZoneInfo(settings.TIME_ZONE)

STATUS_FA = {
    "Created": "ایجادشده",
    "AwaitingPayment": "در انتظار پرداخت",
    "Paid": "پرداخت‌شده",
    "Processing": "در حال شارژ",
    "Completed": "تکمیل",
    "Cancelled": "لغوشده",
    "PaymentFailed": "پرداخت ناموفق",
    "SupplierFailed": "شارژ ناموفق",
    "RefundPending": "در انتظار بازپرداخت",
    "Refunded": "بازپرداخت‌شده",
    "pending": "در انتظار",
    "approved": "تأییدشده",
    "rejected": "ردشده",
    "sent": "ارسال‌شده",
    "skipped": "ارسال نشد",
    "failed": "ناموفق",
    "succeeded": "موفق",
    "needs_review": "نیازمند بررسی",
    "refunded": "بازپرداخت‌شده",
    "partially_refunded": "بخشی بازپرداخت‌شده",
    "refund": "بازپرداخت",
    "release_hold": "آزادسازی سفارش نگه‌داشته",
    "fx_rate": "نرخ ارز",
    "pricing_rule": "قانون قیمت",
}


@register.filter
def fa_status(value):
    return STATUS_FA.get(value, value)


@register.filter
def money(m):
    """{"amount": 1250000, "currency": "IRR"} → "125,000 تومان"."""
    if not m:
        return "—"
    amount, cur = m.get("amount", 0), m.get("currency", "")
    if cur == "IRR":
        return f"{amount // 10:,} تومان"
    if cur in ("AFN", "USD", "EUR"):
        return f"{amount / 100:,.2f} {cur}"
    return f"{amount:,} {cur}"


@register.filter
def localtime_str(value):
    if not value:
        return "—"
    if isinstance(value, str):
        try:
            value = datetime.fromisoformat(value.replace("Z", "+00:00"))
        except ValueError:
            return value
    return value.astimezone(LOCAL).strftime("%Y-%m-%d %H:%M")


@register.filter
def bps_pct(value):
    try:
        return f"{int(value) / 100:.2f}٪"
    except (TypeError, ValueError):
        return "—"


@register.filter
def get(d, key):
    return (d or {}).get(key)


HELD_REASONS = {
    "payment_needs_review": "بانک مبلغی متفاوت با قیمت برداشت کرده؛ فقط بازگرداندن دونفره",
    "paid_amount_mismatch": "مبلغ پرداخت با قیمت قفل‌شده برابر نیست",
    "payment_mismatch": "پرداخت با سفارش هم‌خوان نیست",
    "paid_after_close": "پرداخت پس از بسته شدن سفارش رسید",
    "supplier_order_mismatch": "سفارش تأمین‌کننده با این سفارش هم‌خوان نیست",
    "supplier_face_value_mismatch": "مبلغ شارژ تأمین‌کننده با سفارش برابر نیست",
    "supplier_succeeded_after_failure": "تأمین‌کننده پس از اعلام شکست، موفقیت گزارش داد",
}


@register.filter
def held_label(code):
    """Persian explanation of a hold reason (the code stays visible too)."""
    return HELD_REASONS.get(code or "", "")
