import hashlib
import json

from django.conf import settings
from django.db import connection, models, transaction

from . import crypto
from .roles import ROLES


class StaffProfile(models.Model):
    """One role per person; 2FA is mandatory (secret encrypted at rest)."""

    user = models.OneToOneField(settings.AUTH_USER_MODEL, on_delete=models.PROTECT, related_name="staff")
    role = models.CharField(max_length=20, choices=list(ROLES.items()))
    totp_secret_enc = models.TextField(blank=True, default="")
    totp_confirmed_at = models.DateTimeField(null=True, blank=True)
    last_totp_step = models.BigIntegerField(default=0)
    failed_attempts = models.PositiveIntegerField(default=0)
    locked_until = models.DateTimeField(null=True, blank=True)
    created_by = models.CharField(max_length=150, blank=True, default="")
    created_at = models.DateTimeField(auto_now_add=True)

    def __str__(self) -> str:
        return f"{self.user.username} ({self.role})"

    def set_totp_secret(self, secret: str) -> None:
        self.totp_secret_enc = crypto.encrypt(secret, f"totp:{self.user_id}")

    def totp_secret(self) -> str:
        return crypto.decrypt(self.totp_secret_enc, f"totp:{self.user_id}") if self.totp_secret_enc else ""


class ImmutableError(Exception):
    pass


GENESIS = "0" * 64


class AuditLog(models.Model):
    """Every admin action, append-only, hash-chained: each entry's hash covers
    the previous one, so a changed or removed entry breaks the chain. The
    database refuses UPDATE, DELETE and TRUNCATE (trigger, PostgreSQL)."""

    at = models.DateTimeField()
    actor = models.CharField(max_length=150)
    role = models.CharField(max_length=20, blank=True, default="")
    action = models.CharField(max_length=80)
    target_type = models.CharField(max_length=40, blank=True, default="")
    target_id = models.CharField(max_length=100, blank=True, default="")
    outcome = models.CharField(max_length=20)  # ok | denied | failed
    before = models.JSONField(null=True, blank=True)
    after = models.JSONField(null=True, blank=True)
    ip = models.CharField(max_length=45, blank=True, default="")
    user_agent = models.CharField(max_length=200, blank=True, default="")
    request_id = models.CharField(max_length=64, blank=True, default="")
    prev_hash = models.CharField(max_length=64)
    hash = models.CharField(max_length=64, unique=True)

    class Meta:
        ordering = ["-id"]
        indexes = [models.Index(fields=["target_type", "target_id"]), models.Index(fields=["actor", "-id"])]

    def __str__(self) -> str:
        return f"#{self.id} {self.actor} {self.action}"

    def save(self, *args, **kwargs):
        if not self._state.adding:
            raise ImmutableError("audit entries cannot be changed")
        with transaction.atomic():
            if connection.vendor == "postgresql":
                with connection.cursor() as c:
                    c.execute("SELECT pg_advisory_xact_lock(7001)")  # one writer extends the chain at a time
            last = AuditLog.objects.order_by("-id").values_list("hash", flat=True).first()
            self.prev_hash = last or GENESIS
            self.hash = self.compute_hash()
            super().save(*args, **kwargs)

    def delete(self, *args, **kwargs):
        raise ImmutableError("audit entries cannot be deleted")

    def payload(self) -> str:
        return json.dumps(
            {
                "at": self.at.isoformat(),
                "actor": self.actor,
                "role": self.role,
                "action": self.action,
                "target_type": self.target_type,
                "target_id": self.target_id,
                "outcome": self.outcome,
                "before": self.before,
                "after": self.after,
                "ip": self.ip,
                "user_agent": self.user_agent,
                "request_id": self.request_id,
                "prev_hash": self.prev_hash,
            },
            sort_keys=True,
            ensure_ascii=False,
            separators=(",", ":"),
            default=str,
        )

    def compute_hash(self) -> str:
        return hashlib.sha256(self.payload().encode()).hexdigest()


def verify_chain() -> dict:
    """Walks the whole log; returns where the chain first breaks, if it does."""
    prev = GENESIS
    n = 0
    for e in AuditLog.objects.order_by("id").iterator():
        n += 1
        if e.prev_hash != prev or e.compute_hash() != e.hash:
            return {"ok": False, "checked": n, "broken_at": e.id}
        prev = e.hash
    return {"ok": True, "checked": n, "broken_at": None}
