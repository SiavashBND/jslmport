"""HTTP client for the Go services' internal APIs (CLAUDE.md rule 7: the
panel never touches their databases).

The panel's service account (client credentials, scope "admin") gets a
short-lived token from identity-service; every call carries X-Request-ID,
and actions carry the acting person (admin_id), their IP (X-Admin-IP) and an
Idempotency-Key, so a double click or a retried request never acts twice."""

import logging
import threading
import time
import uuid

import requests
from django.conf import settings

from apps.accounts.request_context import current_request_id

log = logging.getLogger(__name__)


class ApiError(Exception):
    def __init__(self, status: int, code: str, message: str, details=None):
        super().__init__(f"{status} {code}: {message}")
        self.status = status
        self.code = code
        self.message = message
        self.details = details or {}


class ServiceUnavailable(ApiError):
    pass


class _TokenCache:
    def __init__(self):
        self._lock = threading.Lock()
        self._token = ""
        self._expires = 0.0

    def get(self, session: requests.Session) -> str:
        with self._lock:
            if self._token and time.monotonic() < self._expires - 30:
                return self._token
            try:
                r = session.post(
                    settings.SERVICES["identity"] + "/internal/v1/auth/token",
                    json={"client_id": settings.SERVICE_CLIENT_ID, "client_secret": settings.SERVICE_CLIENT_SECRET, "scope": ["admin"]},
                    timeout=settings.SERVICE_TIMEOUT_SECONDS,
                )
            except requests.RequestException as e:
                raise ServiceUnavailable(503, "IDENTITY_UNAVAILABLE", "identity-service did not answer") from e
            if r.status_code != 200:
                raise ApiError(r.status_code, "SERVICE_TOKEN_REFUSED", "the panel's service account was refused")
            body = r.json()
            self._token = body["access_token"]
            self._expires = time.monotonic() + int(body.get("expires_in", 300))
            return self._token

    def clear(self):
        with self._lock:
            self._token = ""


tokens = _TokenCache()
_session = requests.Session()


def call(
    service: str, method: str, path: str, *, params=None, json=None, admin_ip: str = "", idempotency_key: str = "", retry_auth: bool = True
):
    headers = {"Authorization": "Bearer " + tokens.get(_session), "X-Request-ID": current_request_id() or str(uuid.uuid4())}
    if admin_ip:
        headers["X-Admin-IP"] = admin_ip
    if idempotency_key:
        headers["Idempotency-Key"] = idempotency_key
    if params:
        params = {k: v for k, v in params.items() if v not in (None, "")}
    url = settings.SERVICES[service] + path
    try:
        r = _session.request(method, url, params=params, json=json, headers=headers, timeout=settings.SERVICE_TIMEOUT_SECONDS)
    except requests.RequestException as e:
        log.warning("service call failed", extra={"action": f"{method} {service}{path.split('?')[0]}"})
        raise ServiceUnavailable(503, "SERVICE_UNAVAILABLE", f"{service} did not answer") from e
    if r.status_code == 401 and retry_auth:
        tokens.clear()
        return call(service, method, path, params=params, json=json, admin_ip=admin_ip, idempotency_key=idempotency_key, retry_auth=False)
    if r.status_code >= 400:
        try:
            err = r.json().get("error", {})
        except ValueError:
            err = {}
        cls = ServiceUnavailable if r.status_code >= 500 else ApiError
        raise cls(r.status_code, err.get("code", "ERROR"), err.get("message", r.reason), err.get("details"))
    if r.status_code == 204 or not r.content:
        return {}
    return r.json()
