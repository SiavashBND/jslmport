import re
import uuid
from datetime import UTC
from zoneinfo import ZoneInfo

from django import forms
from django.conf import settings
from django.contrib.auth.password_validation import validate_password

from apps.accounts.roles import ROLES

RATE = re.compile(r"^[0-9]+(\.[0-9]{1,8})?$")
LOCAL = ZoneInfo(settings.TIME_ZONE)


def to_utc(dt) -> str | None:
    """A time typed in the panel (Tehran time) as UTC ISO-8601."""
    if dt is None:
        return None
    if dt.tzinfo is None:
        dt = dt.replace(tzinfo=LOCAL)
    return dt.astimezone(UTC).strftime("%Y-%m-%dT%H:%M:%SZ")


class LocalDateTime(forms.DateTimeField):
    widget = forms.DateTimeInput(attrs={"type": "datetime-local"}, format="%Y-%m-%dT%H:%M")

    def __init__(self, **kw):
        super().__init__(input_formats=["%Y-%m-%dT%H:%M", "%Y-%m-%d %H:%M"], **kw)


class ActionForm(forms.Form):
    """An order action. The idempotency key is made when the page is drawn,
    so a double submit or a browser retry repeats the same action, not a
    second one."""

    reason = forms.CharField(min_length=3, max_length=500, widget=forms.Textarea(attrs={"rows": 2}))
    idempotency_key = forms.UUIDField(widget=forms.HiddenInput)

    @classmethod
    def fresh(cls):
        return cls(initial={"idempotency_key": str(uuid.uuid4())})


class DecisionForm(forms.Form):
    reason = forms.CharField(max_length=500, required=False, widget=forms.Textarea(attrs={"rows": 2}))


class BlockForm(forms.Form):
    kind = forms.ChoiceField(choices=[("msisdn", "شماره گیرنده"), ("user", "کاربر (شناسه)")])
    value = forms.CharField(max_length=64)
    reason = forms.CharField(min_length=3, max_length=500)
    expires_at = LocalDateTime(required=False, label="انقضا (اختیاری)")
    unblock = forms.BooleanField(required=False, widget=forms.HiddenInput)


def _rate(value: str) -> str:
    v = (value or "").strip()
    if not RATE.match(v) or float(v) <= 0:
        raise forms.ValidationError("عدد مثبت با حداکثر ۸ رقم اعشار")
    return v


class FxChangeForm(forms.Form):
    """The two legs of the AFN→pay-currency rate plus a second source for the
    pay leg. The sources of the AFN leg and the reference are fixed by policy
    (Iran: DAB and Bonbast); pricing-service checks them again. Labels name the
    pay currency and reference source from settings."""

    afn_rate = forms.CharField(label="افغانی به ازای هر دلار (د افغانستان بانک)", max_length=30)
    afn_observed_at = LocalDateTime(label="زمان خواندن نرخ DAB")
    irr_rate = forms.CharField(max_length=30)
    irr_source = forms.CharField(max_length=100)
    irr_observed_at = LocalDateTime(label="زمان خواندن منبع اصلی")
    ref_rate = forms.CharField(max_length=30)
    ref_observed_at = LocalDateTime()
    valid_from = LocalDateTime(label="اعتبار از")
    valid_until = LocalDateTime(label="اعتبار تا")
    reason = forms.CharField(label="دلیل", min_length=3, max_length=500)

    def __init__(self, *args, **kwargs):
        super().__init__(*args, **kwargs)
        cur, ref = settings.PAY_CURRENCY_NAME, settings.FX_REFERENCE_NAME
        self.fields["irr_rate"].label = f"{cur} به ازای هر دلار (منبع اصلی)"
        self.fields["irr_source"].label = f"منبع اصلی {cur}"
        self.fields["ref_rate"].label = f"{cur} به ازای هر دلار ({ref}، مرجع دوم)"
        self.fields["ref_observed_at"].label = f"زمان خواندن {ref}"

    def clean_afn_rate(self):
        return _rate(self.cleaned_data["afn_rate"])

    def clean_irr_rate(self):
        return _rate(self.cleaned_data["irr_rate"])

    def clean_ref_rate(self):
        return _rate(self.cleaned_data["ref_rate"])

    def payload(self, afn_source: str, ref_source: str) -> dict:
        d = self.cleaned_data
        return {
            "afn_per_usd": {"rate": d["afn_rate"], "source": afn_source, "observed_at": to_utc(d["afn_observed_at"])},
            "irr_per_usd": {"rate": d["irr_rate"], "source": d["irr_source"].strip(), "observed_at": to_utc(d["irr_observed_at"])},
            "irr_per_usd_reference": {"rate": d["ref_rate"], "source": ref_source, "observed_at": to_utc(d["ref_observed_at"])},
            "valid_from": to_utc(d["valid_from"]),
            "valid_until": to_utc(d["valid_until"]),
        }


class RuleChangeForm(forms.Form):
    scope = forms.ChoiceField(
        label="دامنه", choices=[("global", "همه"), ("country", "کشور"), ("operator", "اپراتور"), ("product", "محصول")]
    )
    scope_ref = forms.CharField(label="مرجع دامنه", max_length=64, required=False)
    margin_bps = forms.IntegerField(label="حاشیه (واحد پایه، ۱۰۰ = ۱٪)", min_value=0, max_value=10000)
    discount_bps = forms.IntegerField(label="تخفیف (واحد پایه)", min_value=0, max_value=10000, initial=0)
    fixed_fee_irr = forms.IntegerField(label="کارمزد ثابت (ریال)", min_value=0, required=False)
    priority = forms.IntegerField(label="اولویت", min_value=0, max_value=1000, initial=100)
    active = forms.BooleanField(label="فعال", required=False, initial=True)
    valid_from = LocalDateTime(label="اعتبار از")
    valid_until = LocalDateTime(label="اعتبار تا", required=False)
    reason = forms.CharField(label="دلیل", min_length=3, max_length=500)

    def clean(self):
        d = super().clean()
        if d.get("scope") == "global":
            d["scope_ref"] = ""
        elif not d.get("scope_ref"):
            self.add_error("scope_ref", "برای این دامنه لازم است")
        return d

    def payload(self) -> dict:
        d = self.cleaned_data
        body = {
            "scope": d["scope"],
            "scope_ref": d["scope_ref"] or None,
            "margin_bps": d["margin_bps"],
            "discount_bps": d["discount_bps"] or 0,
            "priority": d["priority"],
            "active": bool(d["active"]),
            "valid_from": to_utc(d["valid_from"]),
            "valid_until": to_utc(d.get("valid_until")),
        }
        if d.get("fixed_fee_irr"):
            body["fixed_fee"] = {"amount": d["fixed_fee_irr"], "currency": "IRR"}
        return body


EN_NAME = re.compile(r"^[A-Za-z0-9 .,+\-/()]{1,32}$")


class ProductForm(forms.Form):
    name_fa = forms.CharField(label="نام فارسی", max_length=200)
    name_prs = forms.CharField(label="نام دری", max_length=200)
    name_ps = forms.CharField(label="نام پشتو", max_length=200, required=False)
    name_en = forms.CharField(
        label="نام انگلیسی (در پیامک)", max_length=32, help_text="فقط حروف لاتین، حداکثر ۳۲ نویسه — تا پیامک یک‌بخشی بماند"
    )
    status = forms.ChoiceField(label="وضعیت", choices=[("draft", "پیش‌نویس"), ("published", "منتشرشده"), ("archived", "بایگانی")])

    def clean_name_en(self):
        v = self.cleaned_data["name_en"].strip()
        if not EN_NAME.match(v):
            raise forms.ValidationError("فقط حروف و اعداد لاتین، حداکثر ۳۲ نویسه")
        return v


class StaffCreateForm(forms.Form):
    username = forms.RegexField(
        label="نام کاربری",
        regex=r"^[a-z][a-z0-9._-]{2,49}$",
        max_length=50,
        help_text="حروف کوچک لاتین؛ همین نام در دفتر رویدادها ثبت می‌شود",
    )
    full_name = forms.CharField(label="نام و نام خانوادگی", max_length=150)
    role = forms.ChoiceField(label="نقش", choices=list(ROLES.items()))
    password = forms.CharField(label="رمز موقت", widget=forms.PasswordInput, min_length=12)

    def clean_password(self):
        pw = self.cleaned_data["password"]
        validate_password(pw)
        return pw


class StaffRoleForm(forms.Form):
    role = forms.ChoiceField(choices=list(ROLES.items()))
    reason = forms.CharField(min_length=3, max_length=300)


class StaffActionForm(forms.Form):
    reason = forms.CharField(min_length=3, max_length=300)
