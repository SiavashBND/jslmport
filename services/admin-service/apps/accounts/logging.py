"""JSON log lines with the platform's fixed fields; phone numbers masked."""

import json
import logging
import re
from datetime import UTC, datetime

from .request_context import current_request_id

PHONE = re.compile(r"\+?(\d{2,3})(\d{3})\d{2,5}(\d{4})")


def mask_text(s: str) -> str:
    return PHONE.sub(lambda m: f"+{m.group(1)}{m.group(2)}***{m.group(3)}", s)


class JSONFormatter(logging.Formatter):
    def format(self, record: logging.LogRecord) -> str:
        out = {
            "ts": datetime.fromtimestamp(record.created, UTC).isoformat(),
            "level": record.levelname.lower(),
            "service": "admin-service",
            "request_id": current_request_id(),
            "logger": record.name,
            "msg": mask_text(record.getMessage()),
        }
        for k in ("actor", "action", "order_id", "status"):
            if hasattr(record, k):
                out[k] = getattr(record, k)
        if record.exc_info:
            out["error"] = mask_text(self.formatException(record.exc_info))
        return json.dumps(out, ensure_ascii=False)
