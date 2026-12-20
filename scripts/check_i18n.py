#!/usr/bin/env python3
"""Check contracts/i18n/messages.v1.json: every text exists in every language,
is not empty, and uses exactly the same {placeholders} in each language.
Also prints how many SMS parts each text takes with realistic sample values
(Unicode SMS: 70 characters in one part, 67 per part when split; GSM-7: 160/153)."""
import json
import pathlib
import re
import sys

PATH = pathlib.Path(__file__).resolve().parent.parent / "contracts/i18n/messages.v1.json"
PH = re.compile(r"\{([a-z_]+)\}")
SECTIONS = ("sms", "order_status", "errors", "app")
# Longest realistic values: order numbers are ORD-YYYYMMDD-NNNNNN, msisdn is masked.
# order_ref is the short order reference (sequence of ORD-YYYYMMDD-NNNNNN), up to 7 digits.
SAMPLE = {"order_no": "ORD-20261219-000123", "order_ref": "1234567", "amount": "1,250,000", "msisdn": "+9379***4567",
          "code": "123456", "support_phone": "021-12345678"}
PRODUCT = {"fa": "بسته ۱۰ گیگ ماهانه", "prs": "بسته ۱۰ گیگ ماهوار", "ps": "د ۱۰ ګیګ میاشتنی پېکېج",
           "en": "10 GB monthly"}
# English SMS (the only SMS language sent, decision of 2026-12) must stay one part
# even with the longest product name the panel allows (32 ASCII characters).
EN_PRODUCT_MAX = "x" * 32
GSM7 = set("@£$¥èéùìòÇ\nØø\rÅåΔ_ΦΓΛΩΠΨΣΘΞÆæßÉ !\"#¤%&'()*+,-./0123456789:;<=>?¡ABCDEFGHIJKLMNOPQRSTUVWXYZ"
           "ÄÖÑÜ§¿abcdefghijklmnopqrstuvwxyzäöñüà")


def sms_parts(text: str) -> int:
    """Parts an SMS of this text takes (same rule as notification-service)."""
    if all(c in GSM7 for c in text):
        one, many = 160, 153
    else:
        one, many = 70, 67
    n = len(text)
    return 1 if n <= one else -(-n // many)


def main() -> int:
    data = json.loads(PATH.read_text(encoding="utf-8"))
    langs = data["languages"]
    errors, count = [], 0
    for section in SECTIONS:
        for key, entry in data[section].items():
            count += 1
            want = None
            for lang in langs:
                text = entry.get(lang, "")
                if not text.strip():
                    errors.append(f"{section}.{key}: missing {lang}")
                    continue
                got = sorted(PH.findall(text))
                if want is None:
                    want = got
                elif got != want:
                    errors.append(f"{section}.{key}: {lang} placeholders {got} != {want}")
    print("SMS parts with sample values (" + ", ".join(langs) + "):")
    for key, entry in data["sms"].items():
        parts = []
        for lang in langs:
            text = entry.get(lang, "").format_map({**SAMPLE, "product": PRODUCT[lang]})
            parts.append(f"{lang} {len(text)}ch/{sms_parts(text)}")
        print(f"  {key:20} " + "  ".join(parts))
        if "en" in langs:
            worst = entry["en"].format_map({**SAMPLE, "product": EN_PRODUCT_MAX})
            if sms_parts(worst) != 1:
                errors.append(f"sms.{key}: English SMS takes {sms_parts(worst)} parts ({len(worst)} chars) "
                              "with the longest values; it must be one part")
    for e in errors:
        print("i18n:", e, file=sys.stderr)
    if errors:
        return 1
    print(f"i18n: {count} texts OK in {', '.join(langs)}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
