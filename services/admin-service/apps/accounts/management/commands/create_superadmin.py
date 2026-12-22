"""Creates the first superadmin (seed). Password from --password-file or
ADMIN_BOOTSTRAP_PASSWORD(_FILE); never on the command line. Does nothing
if any superadmin exists. Two-step login is enrolled at first sign-in."""

import os
from pathlib import Path

from django.contrib.auth.models import User
from django.contrib.auth.password_validation import validate_password
from django.core.management.base import BaseCommand, CommandError
from django.db import transaction
from django.utils import timezone

from apps.accounts.models import AuditLog, StaffProfile
from apps.accounts.roles import SUPERADMIN


class Command(BaseCommand):
    help = "Create the first superadmin if none exists."

    def add_arguments(self, parser):
        parser.add_argument("--username", default="superadmin")
        parser.add_argument("--password-file")

    def handle(self, *args, username, password_file, **kw):
        path = password_file or os.environ.get("ADMIN_BOOTSTRAP_PASSWORD_FILE")
        password = Path(path).read_text().strip() if path else os.environ.get("ADMIN_BOOTSTRAP_PASSWORD", "")
        if not password:
            raise CommandError("no bootstrap password (ADMIN_BOOTSTRAP_PASSWORD_FILE)")
        with transaction.atomic():
            if StaffProfile.objects.filter(role=SUPERADMIN).exists():
                self.stdout.write("a superadmin exists; nothing to do")
                return
            validate_password(password)
            user = User.objects.create_user(username=username, password=password)
            StaffProfile.objects.create(user=user, role=SUPERADMIN, created_by="bootstrap")
            AuditLog(
                at=timezone.now(),
                actor="bootstrap",
                role="",
                action="people.created",
                target_type="staff",
                target_id=username,
                outcome="ok",
                after={"role": SUPERADMIN},
            ).save()
        self.stdout.write(f"superadmin {username} created; enrol two-step login at first sign-in")
