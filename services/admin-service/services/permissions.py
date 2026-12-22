from functools import wraps

from django.http import HttpResponseForbidden
from django.template.loader import render_to_string

from apps.accounts.roles import allowed

from . import audit


def require(perm: str):
    """The view runs only for roles holding perm; a refusal is audited."""

    def deco(view):
        @wraps(view)
        def wrapper(request, *args, **kwargs):
            staff = getattr(request, "staff", None)
            if not allowed(staff.role if staff else None, perm):
                audit.record(request, "access.denied", outcome="denied", target_type="permission", target_id=perm)
                return HttpResponseForbidden(render_to_string("panel/forbidden.html", {"perm": perm}, request))
            return view(request, *args, **kwargs)

        wrapper.required_permission = perm
        return wrapper

    return deco
