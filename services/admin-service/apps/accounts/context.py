from django.conf import settings

from .roles import PERMISSIONS, ROLES


def staff(request):
    s = getattr(request, "staff", None)
    role = s.role if s else None
    return {
        "staff_role": role,
        "staff_role_name": ROLES.get(role, ""),
        "can": {p.replace(".", "_"): role in roles for p, roles in PERMISSIONS.items()} if role else {},
        "support_phone": settings.SUPPORT_PHONE,
    }
