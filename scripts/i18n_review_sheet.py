#!/usr/bin/env python3
"""Build the Pashto review spreadsheet from the repository's texts.

Usage: python3 scripts/i18n_review_sheet.py OUT.xlsx
Sources: contracts/i18n/messages.v1.json, the category drafts in
catalog-service migration 0003 and the sample products in seed.d/catalog_products.py.
Requires openpyxl."""
import ast
import json
import pathlib
import sys

from openpyxl import Workbook
from openpyxl.styles import Alignment, Border, Font, PatternFill, Side
from openpyxl.worksheet.datavalidation import DataValidation

ROOT = pathlib.Path(__file__).resolve().parent.parent
SECTION = {"sms": "پیامک", "order_status": "وضعیت سفارش", "errors": "پیام خطا", "app": "متن اپ"}
USE = {
    "otp": "کد ورود", "payment_succeeded": "پرداخت موفق", "payment_failed": "پرداخت ناموفق",
    "order_completed": "شارژ انجام شد", "order_under_review": "شارژ در حال بررسی",
    "refund_pending": "در حال بازگرداندن پول", "refund_completed": "پول برگشت داده شد",
}
CATEGORIES = [("airtime", "شارژ", "کریدت", "کرېډیټ"),
              ("data-bundles", "بسته اینترنت", "بسته انترنت", "د انټرنېټ پېکېجونه")]


def products():
    tree = ast.parse((ROOT / "scripts/seed.d/catalog_products.py").read_text(encoding="utf-8"))
    rows = [(f"AIRTIME-{a}", f"شارژ {a} افغانی", f"کریدت {a} افغانی", f"{a} افغانۍ کرېډیټ")
            for a in (50, 100, 200, 500)]
    for node in tree.body:
        if isinstance(node, ast.Assign) and getattr(node.targets[0], "id", "") == "DATA":
            rows += [(f"DATA-{t[0]}", t[1], t[2], t[3]) for t in ast.literal_eval(node.value)]
    return rows


def main(out: str) -> None:
    msgs = json.loads((ROOT / "contracts/i18n/messages.v1.json").read_text(encoding="utf-8"))
    rows = []
    for section in ("sms", "order_status", "errors", "app"):
        for key, e in msgs[section].items():
            rows.append((SECTION[section], USE.get(key, e["fa"]), key, e["fa"], e["prs"], e["ps"]))
    for slug, fa, prs, ps in CATEGORIES:
        rows.append(("دسته کالا", fa, slug, fa, prs, ps))
    for code, fa, prs, ps in products():
        rows.append(("نام بسته (نمونه)", fa, code, fa, prs, ps))

    wb = Workbook()
    ws = wb.active
    ws.title = "بازبینی پشتو"
    ws.sheet_view.rightToLeft = True
    head = ["ردیف", "بخش", "کاربرد", "کد فنی (تغییر ندهید)", "فارسی", "دری", "پشتو — پیش‌نویس",
            "درست است؟", "پشتو — متن اصلاح‌شده", "توضیح بازبین"]
    ws.append(head)
    for i, r in enumerate(rows, 1):
        ws.append([i, *r[:2], r[2], r[3], r[4], r[5], "", "", ""])
    thin = Side(style="thin", color="C9D3CF")
    hfill = PatternFill("solid", fgColor="1F6F54")
    edit = PatternFill("solid", fgColor="FFF7DD")
    for c in ws[1]:
        c.font = Font(name="Tahoma", bold=True, color="FFFFFF", size=11)
        c.fill = hfill
        c.alignment = Alignment(horizontal="center", vertical="center", wrap_text=True)
    for row in ws.iter_rows(min_row=2):
        for c in row:
            c.font = Font(name="Tahoma", size=11, bold=c.column == 7)
            c.alignment = Alignment(horizontal="right", vertical="top", wrap_text=True, readingOrder=2)
            c.border = Border(top=thin, bottom=thin, left=thin, right=thin)
            if c.column in (8, 9, 10):
                c.fill = edit
    for col, w in zip("ABCDEFGHIJ", (6, 14, 18, 22, 40, 40, 40, 11, 40, 28)):
        ws.column_dimensions[col].width = w
    ws.freeze_panes = "E2"
    ws.auto_filter.ref = f"A1:J{ws.max_row}"
    dv = DataValidation(type="list", formula1='"بله,خیر"', allow_blank=True)
    ws.add_data_validation(dv)
    dv.add(f"H2:H{ws.max_row}")

    g = wb.create_sheet("راهنما")
    g.sheet_view.rightToLeft = True
    g.column_dimensions["A"].width = 110
    for line in [
        "راهنمای بازبین",
        "۱. برای هر ردیف، ستون «پشتو — پیش‌نویس» را بخوانید.",
        "۲. اگر درست و طبیعی است، در ستون «درست است؟» «بله» را انتخاب کنید.",
        "۳. اگر نه، «خیر» را بزنید و متن درست را در «پشتو — متن اصلاح‌شده» بنویسید.",
        "۴. کلمه‌های داخل {آکولاد} مثل {order_no} یا {amount} جای عدد یا شماره‌اند؛ آن‌ها را عیناً نگه دارید و ترجمه نکنید.",
        "۵. پیامک‌ها تا جای ممکن کوتاه بمانند: هر ۷۰ حرف فارسی یا پشتو یک پیامک جدا حساب می‌شود.",
        "۶. واحد پول خریدار «تومان» است و مبلغ شارژ «افغانی».",
        "۷. ستون‌های «کد فنی»، «فارسی» و «دری» فقط برای مرجع‌اند؛ تغییرشان ندهید.",
        "۸. اگر واژه‌ای در افغانستان رایج‌تر است (مثلاً «کرېډیټ» یا واژه دیگری برای شارژ)، در ستون توضیح بنویسید.",
    ]:
        g.append([line])
    for row in g.iter_rows():
        for c in row:
            c.font = Font(name="Tahoma", size=12, bold=c.row == 1)
            c.alignment = Alignment(horizontal="right", wrap_text=True, readingOrder=2)
    wb.save(out)
    print(f"wrote {out}: {len(rows)} rows")


if __name__ == "__main__":
    if len(sys.argv) != 2:
        sys.exit(__doc__)
    main(sys.argv[1])
