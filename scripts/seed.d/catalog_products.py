"""Create sample catalog products (dev seed). Prices are illustrative only."""
import json
import os
import sys
import urllib.error
import urllib.request

BASE = os.environ["CATALOG_URL"]
TOKEN = os.environ["SERVICE_TOKEN"]

# (code suffix, fa, prs, ps, en, face value in AFN, data MB or None, validity days or None)
# Pashto (ps): the review of 2026-12 replaced "بسته" (feminine) with "پېکېج"
# (masculine), so the adjective changed with it (میاشتنۍ → میاشتنی, ورځنۍ → ورځنی).
# The final word for "bundle" is still an open question (docs/i18n/pashto-review.md).
OLD_PS = {"د ۱ ګیګ میاشتنۍ بسته", "د ۳ ګیګ میاشتنۍ بسته", "د ۱۰ ګیګ میاشتنۍ بسته", "د ۵۰۰ مېګ ورځنۍ بسته"}
AIRTIME = [(a, f"شارژ {a} افغانی", f"کریدت {a} افغانی", f"{a} افغانۍ کرېډیټ", f"{a} AFN airtime", a, None, None)
           for a in (50, 100, 200, 500)]
DATA = [
    ("1GB", "بسته ۱ گیگ ماهانه", "بسته ۱ گیگ ماهوار", "د ۱ ګیګ میاشتنی پېکېج", "1 GB monthly", 100, 1024, 30),
    ("3GB", "بسته ۳ گیگ ماهانه", "بسته ۳ گیگ ماهوار", "د ۳ ګیګ میاشتنی پېکېج", "3 GB monthly", 250, 3072, 30),
    ("10GB", "بسته ۱۰ گیگ ماهانه", "بسته ۱۰ گیگ ماهوار", "د ۱۰ ګیګ میاشتنی پېکېج", "10 GB monthly", 650, 10240, 30),
    ("DAY-500MB", "بسته ۵۰۰ مگ روزانه", "بسته ۵۰۰ مگ روزانه", "د ۵۰۰ مېګ ورځنی پېکېج", "500 MB daily", 25, 500, 1),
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


# Two simulated suppliers: "mock" first, "mock2" as the alternative an admin
# can choose on a manual retry (provider-engine never falls back by itself).
MAPPING = [("mock", 10), ("mock2", 20)]


def ensure_mapping(product_id, code):
    """Map the product to both mock suppliers; returns 1 when it changed."""
    status, cur = call("GET", f"/internal/v1/catalog/products/{product_id}/providers")
    if status != 200:
        sys.exit(f"mappings {code}: {status} {cur}")
    have = {m["provider_code"] for m in cur["items"]}
    if all(p in have for p, _ in MAPPING):
        return 0
    items = [m for m in cur["items"] if m["provider_code"] not in dict(MAPPING)]
    items += [{"provider_code": p, "provider_sku": code, "priority": prio, "active": True} for p, prio in MAPPING]
    status, res = call("PUT", f"/internal/v1/catalog/products/{product_id}/providers", {"items": items})
    if status != 200:
        sys.exit(f"map {code}: {status} {res}")
    return 1


def main():
    _, ops = call("GET", "/api/v1/catalog/operators?country=AF", auth=False)
    _, cats = call("GET", "/api/v1/catalog/categories", auth=False)
    cat = {c["slug"]: c["id"] for c in cats["items"]}
    created = existing = filled = mapped = 0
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
                mapped += ensure_mapping(cur["id"], code)
                if not cur.get("name_ps") or cur["name_ps"] in OLD_PS:
                    # Backfill the Pashto name of a sample product created before it
                    # existed, or replace an earlier draft (never a name set by hand).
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
            ensure_mapping(res["id"], code)
            created += 1
    print(f"catalog: {created} products created, {existing} already present, {filled} given a new Pashto name, "
          f"{mapped} given the second mock supplier")


if __name__ == "__main__":
    main()
