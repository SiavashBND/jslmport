"""Create sample catalog products (dev seed). Prices are illustrative only."""
import json
import os
import sys
import urllib.error
import urllib.request

BASE = os.environ["CATALOG_URL"]
TOKEN = os.environ["SERVICE_TOKEN"]

# (code suffix, fa, prs, ps, en, face value in AFN, data MB or None, validity days or None)
# Pashto (ps) texts are drafts pending review by a native speaker (docs/i18n/pashto-review.md).
AIRTIME = [(a, f"شارژ {a} افغانی", f"کریدت {a} افغانی", f"{a} افغانۍ کرېډیټ", f"{a} AFN airtime", a, None, None)
           for a in (50, 100, 200, 500)]
DATA = [
    ("1GB", "بسته ۱ گیگ ماهانه", "بسته ۱ گیگ ماهوار", "د ۱ ګیګ میاشتنۍ بسته", "1 GB monthly", 100, 1024, 30),
    ("3GB", "بسته ۳ گیگ ماهانه", "بسته ۳ گیگ ماهوار", "د ۳ ګیګ میاشتنۍ بسته", "3 GB monthly", 250, 3072, 30),
    ("10GB", "بسته ۱۰ گیگ ماهانه", "بسته ۱۰ گیگ ماهوار", "د ۱۰ ګیګ میاشتنۍ بسته", "10 GB monthly", 650, 10240, 30),
    ("DAY-500MB", "بسته ۵۰۰ مگ روزانه", "بسته ۵۰۰ مگ روزانه", "د ۵۰۰ مېګ ورځنۍ بسته", "500 MB daily", 25, 500, 1),
]


def call(method, path, body=None, auth=True):
    req = urllib.request.Request(BASE + path, method=method,
                                 data=json.dumps(body).encode() if body is not None else None)
    req.add_header("Content-Type", "application/json")
    if auth:
        req.add_header("Authorization", "Bearer " + TOKEN)
    try:
        with urllib.request.urlopen(req, timeout=10) as res:
            return res.status, json.load(res)
    except urllib.error.HTTPError as e:
        return e.code, json.load(e)


def main():
    _, ops = call("GET", "/api/v1/catalog/operators?country=AF", auth=False)
    _, cats = call("GET", "/api/v1/catalog/categories", auth=False)
    cat = {c["slug"]: c["id"] for c in cats["items"]}
    created = existing = filled = 0
    for op in ops["items"]:
        _, page = call("GET", f"/api/v1/catalog/products?operator={op['code']}&limit=100", auth=False)
        have = {p["code"]: p for p in page["items"]}
        rows = [("AIRTIME-%d" % a[0], "airtime", "airtime") + a[1:] for a in AIRTIME]
        rows += [("DATA-" + d[0], "data_bundle", "data-bundles") + d[1:] for d in DATA]
        for suffix, typ, slug, fa, prs, ps, en, afn, mb, days in rows:
            code = f"{op['code']}-{suffix}"
            body = {"code": code, "category_id": cat[slug], "operator_id": op["id"], "type": typ,
                    "name_fa": fa, "name_prs": prs, "name_ps": ps, "name_en": en, "status": "published",
                    "face_value": {"amount": afn * 100, "currency": "AFN"},
                    "attributes": {"sample": True}}
            if mb:
                body["data_mb"], body["validity_days"] = mb, days
            if code in have:
                existing += 1
                cur = have[code]
                if not cur.get("name_ps"):
                    # Backfill the Pashto name of a sample product created before it existed.
                    upd = {k: cur[k] for k in ("code", "category_id", "operator_id", "type", "name_fa", "name_prs",
                                               "name_en", "status", "face_value", "data_mb", "validity_days", "attributes")
                           if k in cur and cur[k] is not None}
                    upd["name_ps"] = ps
                    status, res = call("PUT", f"/internal/v1/catalog/products/{cur['id']}", upd)
                    if status != 200:
                        sys.exit(f"backfill {code}: {status} {res}")
                    filled += 1
                continue
            status, res = call("POST", "/internal/v1/catalog/products", body)
            if status == 409:
                existing += 1
                continue
            if status != 201:
                sys.exit(f"create {code}: {status} {res}")
            mapping = {"items": [{"provider_code": "mock", "provider_sku": code, "priority": 10, "active": True}]}
            status, res = call("PUT", f"/internal/v1/catalog/products/{res['id']}/providers", mapping)
            if status != 200:
                sys.exit(f"map {code}: {status} {res}")
            created += 1
    print(f"catalog: {created} products created, {existing} already present, {filled} given a Pashto name")


if __name__ == "__main__":
    main()
