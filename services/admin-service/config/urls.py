from django.urls import path

from apps.accounts import views as auth
from apps.panel import people_views, views

urlpatterns = [
    path("healthz", views.healthz),
    path("login/", auth.login_view, name="login"),
    path("logout/", auth.logout_view, name="logout"),
    path("2fa/setup/", auth.setup_2fa, name="setup_2fa"),
    path("2fa/verify/", auth.verify_2fa, name="verify_2fa"),
    path("", views.dashboard, name="dashboard"),
    path("orders/", views.orders, name="orders"),
    path("orders/<uuid:order_id>/", views.order_detail, name="order_detail"),
    path("orders/<uuid:order_id>/<str:action>/", views.order_action, name="order_action"),
    path("approvals/", views.approvals, name="approvals"),
    path("payments/", views.payments, name="payments"),
    path("pricing/", views.pricing, name="pricing"),
    path("pricing/request/<str:kind>/", views.pricing_request, name="pricing_request"),
    path("pricing/changes/<uuid:change_id>/<str:decision>/", views.pricing_decide, name="pricing_decide"),
    path("catalog/", views.catalog, name="catalog"),
    path("catalog/products/<uuid:product_id>/", views.product_edit, name="product_edit"),
    path("providers/", views.providers, name="providers"),
    path("users/", views.users, name="users"),
    path("risk/", views.risk, name="risk"),
    path("risk/block/", views.risk_block, name="risk_block"),
    path("audit/", views.audit_log, name="audit"),
    path("people/", people_views.people_list, name="people"),
    path("people/<int:staff_id>/<str:action>/", people_views.people_action, name="people_action"),
]

handler403 = "apps.panel.errors.forbidden"
handler404 = "apps.panel.errors.not_found"
handler500 = "apps.panel.errors.server_error"
