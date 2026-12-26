package domain

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/siavashbnd/jslmport/shared/go/money"
)

func irr(n int64) *money.Money { return &money.Money{Amount: n, Currency: "IRR"} }

func TestDecide(t *testing.T) {
	user, other := uuid.New(), uuid.New()
	base := Order{ID: uuid.New(), UserID: user, OrderNo: "ORD-20261219-000123", PayAmount: money.Money{Amount: 12_500_000, Currency: "IRR"}}
	with := func(status string, f ...func(*Order)) Order {
		o := base
		o.Status = status
		for _, fn := range f {
			fn(&o)
		}
		return o
	}
	held := func(o *Order) { o.Held = true }
	review := func(o *Order) { o.SupplierReview = true }
	n := func(t Template, amount *money.Money, uid *uuid.UUID) Notification {
		return Notification{Template: t, Amount: amount, UserID: uid}
	}
	for _, tc := range []struct {
		name string
		n    Notification
		o    Order
		want string
	}{
		{"paid", n(TplPaymentSucceeded, irr(12_500_000), &user), with("Paid"), ""},
		{"paid, already sending", n(TplPaymentSucceeded, irr(12_500_000), &user), with("Processing"), ""},
		{"paid but already completed", n(TplPaymentSucceeded, irr(12_500_000), &user), with("Completed"), SkipSuperseded},
		{"paid but already refunded", n(TplPaymentSucceeded, irr(12_500_000), &user), with("Refunded"), SkipSuperseded},
		{"paid another amount", n(TplPaymentSucceeded, irr(12_000_000), &user), with("Paid"), SkipAmountDiffers},
		{"paid, no amount", n(TplPaymentSucceeded, nil, &user), with("Paid"), SkipAmountDiffers},
		{"paid in another currency", n(TplPaymentSucceeded, &money.Money{Amount: 12_500_000, Currency: "USD"}, &user), with("Paid"), SkipAmountDiffers},
		{"paid, order held", n(TplPaymentSucceeded, irr(12_500_000), &user), with("Paid", held), SkipHeld},
		{"event names another user", n(TplPaymentSucceeded, irr(12_500_000), &other), with("Paid"), SkipWrongUser},
		{"payment failed", n(TplPaymentFailed, irr(12_500_000), &user), with("PaymentFailed"), ""},
		{"payment failed, order cancelled", n(TplPaymentFailed, nil, &user), with("Cancelled"), ""},
		{"payment failed but paid later", n(TplPaymentFailed, nil, &user), with("Paid"), SkipSuperseded},
		{"completed", n(TplOrderCompleted, nil, &user), with("Completed"), ""},
		{"completed, held after", n(TplOrderCompleted, nil, &user), with("Completed", held), SkipHeld},
		{"under review", n(TplOrderUnderReview, nil, nil), with("Processing", review), ""},
		{"under review, resolved in time", n(TplOrderUnderReview, nil, nil), with("Processing"), SkipSuperseded},
		{"under review, completed in time", n(TplOrderUnderReview, nil, nil), with("Completed"), SkipSuperseded},
		{"under review, held (internal)", n(TplOrderUnderReview, nil, nil), with("Processing", review, held), SkipHeld},
		{"refund pending", n(TplRefundPending, irr(12_500_000), &user), with("RefundPending"), ""},
		{"refund pending, already refunded", n(TplRefundPending, irr(12_500_000), &user), with("Refunded"), SkipSuperseded},
		{"refund more than paid", n(TplRefundPending, irr(12_500_010), &user), with("RefundPending"), SkipAmountDiffers},
		{"refund of zero", n(TplRefundPending, irr(0), &user), with("RefundPending"), SkipAmountDiffers},
		{"refund in another currency", n(TplRefundCompleted, &money.Money{Amount: 100, Currency: "AFN"}, &user), with("Refunded"), SkipAmountDiffers},
		{"refund completed", n(TplRefundCompleted, irr(12_500_000), &user), with("Refunded"), ""},
		{"partial refund completed", n(TplRefundCompleted, irr(5_000_000), &user), with("Refunded"), ""},
		{"refund completed, no amount", n(TplRefundCompleted, nil, &user), with("Refunded"), SkipAmountDiffers},
		{"held payment refunded (PaymentFailed)", n(TplRefundCompleted, irr(12_400_000), &user), with("PaymentFailed"), ""},
		{"held payment: no \"top-up failed\" text", n(TplRefundPending, irr(12_400_000), &user), with("PaymentFailed"), SkipSuperseded},
		{"held payment refund above the price", n(TplRefundCompleted, irr(12_600_000), &user), with("PaymentFailed"), SkipAmountDiffers},
		{"unknown template", n("welcome", nil, &user), with("Completed"), SkipSuperseded},
	} {
		if got := Decide(tc.n, tc.o); got != tc.want {
			t.Errorf("%s: got %q want %q", tc.name, got, tc.want)
		}
	}
}

func TestAmount(t *testing.T) {
	for in, want := range map[int64]string{0: "0", 10: "1", 12_340: "1,234", 12_500_000: "1,250,000", 10_000_000_000: "1,000,000,000"} {
		if got, err := Amount(money.Money{Amount: in, Currency: "IRR"}, "IRR"); err != nil || got != want {
			t.Errorf("%d: %q %v", in, got, err)
		}
	}
	if got, err := Amount(money.Money{Amount: 1250, Currency: "EUR"}, "EUR"); err != nil || got != "12.50" {
		t.Errorf("EUR texts: %q %v", got, err)
	}
	for _, bad := range []money.Money{{Amount: 15, Currency: "IRR"}, {Amount: 100, Currency: "USD"}, {Amount: 1250, Currency: "EUR"}, {Amount: -10, Currency: "IRR"}} {
		if _, err := Amount(bad, "IRR"); !errors.Is(err, ErrRender) {
			t.Errorf("%v accepted", bad)
		}
	}
}

func TestRender(t *testing.T) {
	got, err := Render("فرمایش {order_no}: {amount} تومان", map[string]string{"order_no": "ORD-1", "amount": "1,000"})
	if err != nil || got != "فرمایش ORD-1: 1,000 تومان" {
		t.Fatalf("%q %v", got, err)
	}
	if got, err := Render("no placeholders", nil); err != nil || got != "no placeholders" {
		t.Fatalf("%q %v", got, err)
	}
	for _, bad := range []struct {
		text string
		vars map[string]string
	}{
		{"{missing}", map[string]string{}},
		{"{empty}", map[string]string{"empty": " "}},
		{"broken {order_no", map[string]string{"order_no": "x"}},
	} {
		if _, err := Render(bad.text, bad.vars); !errors.Is(err, ErrRender) {
			t.Errorf("%q rendered", bad.text)
		}
	}
	// A value that itself looks like a placeholder is not expanded again.
	if got, _ := Render("{a}", map[string]string{"a": "{b}", "b": "x"}); got != "{b}" {
		t.Errorf("double expansion: %q", got)
	}
}

func TestVars(t *testing.T) {
	o := Order{OrderNo: "ORD-20261219-000123", RecipientMSISDN: "+93799123456", PayAmount: money.Money{Amount: 12_500_000, Currency: "IRR"},
		Product: ProductNames{FA: "شارژ 100 افغانی", PRS: "کریدت 100 افغانی", EN: "100 AFN airtime"}}
	v, err := Vars(Notification{}, o, "ps", "021-1234", "IRR")
	if err != nil {
		t.Fatal(err)
	}
	// The recipient number is masked; Pashto name falls back to Dari.
	if v["msisdn"] != "+93799***3456" || v["amount"] != "1,250,000" || v["product"] != "کریدت 100 افغانی" || v["support_phone"] != "021-1234" {
		t.Fatalf("%v", v)
	}
	// The event's amount (a refund) wins over the order's price.
	if v, _ := Vars(Notification{Amount: irr(5_000_000)}, o, "fa", "", "IRR"); v["amount"] != "500,000" {
		t.Fatalf("refund amount: %v", v["amount"])
	}
	o.PayAmount = money.Money{Amount: 5, Currency: "IRR"}
	if _, err := Vars(Notification{}, o, "fa", "", "IRR"); !errors.Is(err, ErrRender) {
		t.Fatal("fraction of a toman accepted")
	}
}

func TestProductNamesAndLanguage(t *testing.T) {
	p := ProductNames{FA: "fa", PRS: "prs", PS: "ps", EN: "en"}
	for lang, want := range map[string]string{"fa": "fa", "prs": "prs", "ps": "ps", "en": "en", "xx": "fa"} {
		if got := p.For(lang); got != want {
			t.Errorf("%s: %s", lang, got)
		}
	}
	if (ProductNames{PRS: "prs"}).For("fa") != "prs" || (ProductNames{FA: "fa"}).For("en") != "fa" || (ProductNames{}).For("ps") != "" {
		t.Error("fallbacks")
	}
	for in, want := range map[string]string{"ps": "ps", "prs": "prs", "en": "en", "fa": "fa", "": "fa", "de": "fa"} {
		if Language(in) != want {
			t.Errorf("language %q", in)
		}
	}
}

func TestSMSLanguage(t *testing.T) {
	en := []string{"en"}
	all := []string{"fa", "prs", "ps", "en"}
	for _, tc := range []struct {
		user    string
		enabled []string
		want    string
	}{
		{"fa", en, "en"}, {"ps", en, "en"}, {"", en, "en"}, {"en", en, "en"},
		{"ps", all, "ps"}, {"prs", all, "prs"}, {"de", all, "fa"},
		{"ps", []string{"fa", "en"}, "en"}, {"ps", []string{"fa"}, "fa"}, {"ps", nil, "en"},
	} {
		if got := SMSLanguage(tc.user, tc.enabled); got != tc.want {
			t.Errorf("%q %v: %s, want %s", tc.user, tc.enabled, got, tc.want)
		}
	}
}

func TestOrderRef(t *testing.T) {
	for in, want := range map[string]string{
		"ORD-20261219-000123":  "123",
		"ORD-20261219-1234567": "1234567",
		"ORD-20261219-000000":  "ORD-20261219-000000",
		"ORD-2026121-000123":   "ORD-2026121-000123",
		"ORD-2026121x-000123":  "ORD-2026121x-000123",
		"XYZ-20261219-000123":  "XYZ-20261219-000123",
		"ORD-20261219-":        "ORD-20261219-",
		"":                     "",
	} {
		if got := OrderRef(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

func TestParts(t *testing.T) {
	for _, tc := range []struct {
		text string
		want int
	}{
		{strings.Repeat("a", 160), 1},
		{strings.Repeat("a", 161), 2},
		{strings.Repeat("a", 306), 2},
		{strings.Repeat("a", 307), 3},
		{strings.Repeat("پ", 70), 1},
		{strings.Repeat("پ", 71), 2},
		{strings.Repeat("پ", 134), 2},
		{strings.Repeat("پ", 135), 3},
		{strings.Repeat("a", 69) + "€", 1}, // € is not in the basic set: Unicode
		{strings.Repeat("a", 70) + "€", 2},
		{"", 1},
	} {
		if got := Parts(tc.text); got != tc.want {
			t.Errorf("%d runes: %d parts, want %d", len([]rune(tc.text)), got, tc.want)
		}
	}
}

func TestBackoff(t *testing.T) {
	want := []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute}
	for i, w := range want {
		if got := Backoff(i + 1); got != w {
			t.Errorf("attempt %d: %v", i+1, got)
		}
	}
	if Backoff(50) != 30*time.Minute {
		t.Error("cap")
	}
}

func TestTriggers(t *testing.T) {
	for ev, tr := range Triggers {
		if tr.Producer == "" || stillTrue[tr.Template] == nil {
			t.Errorf("%s: incomplete trigger %+v", ev, tr)
		}
	}
	if !Triggers["SupplierOrderUnderReview"].Delayed || Triggers["PaymentSucceeded"].Delayed {
		t.Error("only the under-review message waits")
	}
}
