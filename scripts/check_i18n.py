#!/usr/bin/env python3
"""Check contracts/i18n/messages.v1.json: every text exists in every language,
is not empty, and uses exactly the same {placeholders} in each language."""
import json
import pathlib
import re
import sys

PATH = pathlib.Path(__file__).resolve().parent.parent / "contracts/i18n/messages.v1.json"
PH = re.compile(r"\{([a-z_]+)\}")


def main() -> int:
    data = json.loads(PATH.read_text(encoding="utf-8"))
    langs = data["languages"]
    errors, count = [], 0
    for section in ("sms", "order_status", "errors"):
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
    for e in errors:
        print("i18n:", e, file=sys.stderr)
    if errors:
        return 1
    print(f"i18n: {count} texts OK in {', '.join(langs)}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
