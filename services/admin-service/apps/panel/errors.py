from django.shortcuts import render


def forbidden(request, exception=None):
    return render(request, "panel/forbidden.html", status=403)


def not_found(request, exception=None):
    return render(request, "panel/error.html", {"title": "پیدا نشد"}, status=404)


def server_error(request):
    return render(request, "panel/error.html", {"title": "خطای داخلی"}, status=500)
