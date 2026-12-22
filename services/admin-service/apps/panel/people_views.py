from django.contrib import messages
from django.shortcuts import get_object_or_404, redirect, render
from django.views.decorators.http import require_POST

from apps.accounts.models import StaffProfile
from services import people
from services.permissions import require

from .forms import StaffActionForm, StaffCreateForm, StaffRoleForm


@require("people.manage")
def people_list(request):
    form = StaffCreateForm(request.POST or None)
    if request.method == "POST" and form.is_valid():
        try:
            people.create(request, **form.cleaned_data)
        except people.StaffingError as e:
            messages.error(request, str(e))
        else:
            messages.success(request, "حساب ساخته شد؛ در اولین ورود باید ورود دومرحله‌ای را فعال کند.")
            return redirect("people")
    staff = StaffProfile.objects.select_related("user").order_by("role", "user__username")
    return render(
        request, "panel/people.html", {"staff": staff, "form": form, "role_form": StaffRoleForm(), "warnings": people.staffing_warnings()}
    )


@require_POST
@require("people.manage")
def people_action(request, staff_id, action):
    staff = get_object_or_404(StaffProfile.objects.select_related("user"), pk=staff_id)
    form = (StaffRoleForm if action == "role" else StaffActionForm)(request.POST)
    if not form.is_valid():
        messages.error(request, "دلیل لازم است.")
        return redirect("people")
    reason = form.cleaned_data["reason"]
    try:
        if action == "role":
            people.change_role(request, staff, form.cleaned_data["role"], reason)
        elif action == "deactivate":
            people.set_active(request, staff, False, reason)
        elif action == "activate":
            people.set_active(request, staff, True, reason)
        elif action == "reset_2fa":
            people.reset_2fa(request, staff, reason)
        elif action == "unlock":
            people.unlock(request, staff, reason)
        else:
            messages.error(request, "اقدام نامعتبر")
            return redirect("people")
    except people.StaffingError as e:
        messages.error(request, str(e))
    else:
        messages.success(request, "انجام شد.")
    return redirect("people")
