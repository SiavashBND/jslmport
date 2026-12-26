// Package domain holds notification-service's rules: which event becomes
// which SMS, whether it is still true when it is about to be sent, and how
// the text is rendered. No database, no HTTP.
package domain

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/siavashbnd/jslmport/shared/go/mask"
	"github.com/siavashbnd/jslmport/shared/go/money"
)

// Template is a message key in contracts/i18n/messages.v1.json ("sms" section).
type Template string

const (
	TplPaymentSucceeded Template = "payment_succeeded"
	TplPaymentFailed    Template = "payment_failed"
	TplOrderCompleted   Template = "order_completed"
	TplOrderUnderReview Template = "order_under_review"
	TplRefundPending    Template = "refund_pending"
	TplRefundCompleted  Template = "refund_completed"
)

// Trigger says which event (from which producer) queues which template.
type Trigger struct {
	Producer string
	Template Template
	// Delayed: queued now, sent UNDER_REVIEW_SMS_DELAY after the event. "Under
	// review" only: a supplier answer that is late by a minute is not worth an SMS.
	Delayed bool
}

// Triggers by event type. Anything else on the queue is foreign.
var Triggers = map[string]Trigger{
	"PaymentSucceeded":         {Producer: "payment-service", Template: TplPaymentSucceeded},
	"PaymentFailed":            {Producer: "payment-service", Template: TplPaymentFailed},
	"OrderCompleted":           {Producer: "order-service", Template: TplOrderCompleted},
	"SupplierOrderUnderReview": {Producer: "provider-engine", Template: TplOrderUnderReview, Delayed: true},
	"RefundRequested":          {Producer: "order-service", Template: TplRefundPending},
	"RefundCompleted":          {Producer: "payment-service", Template: TplRefundCompleted},
}

// Status of a notification.
type Status string

const (
	StatusPending Status = "pending"
	StatusSent    Status = "sent"
	StatusSkipped Status = "skipped" // no longer true, opted out, too late…
	StatusFailed  Status = "failed"  // gave up; an alert fires
)

// Channel; SMS only in the MVP (push comes with the apps).
const ChannelSMS = "sms"

// Notification is one message to one user about one order. It stores no
// phone number and no text: both are looked up and rendered at send time.
type Notification struct {
	ID            uuid.UUID
	EventID       uuid.UUID
	EventType     string
	OrderID       uuid.UUID
	UserID        *uuid.UUID // from the event; nil when the event has none
	Channel       string
	Template      Template
	Amount        *money.Money // amount the event reported (payments, refunds)
	CorrelationID string
	Status        Status
	SkipReason    string
	Language      string
	Parts         int
	ProviderRef   string
	Attempts      int
	LastError     string
	SendAfter     time.Time
	NextAttemptAt time.Time
	CreatedAt     time.Time
	SentAt        *time.Time
	UpdatedAt     time.Time
}

// Order is what order-service says about the order at send time.
type Order struct {
	ID              uuid.UUID
	OrderNo         string
	UserID          uuid.UUID
	Status          string
	RecipientMSISDN string
	PayAmount       money.Money
	Held            bool // stopped for a person (money or top-up mismatch)
	SupplierReview  bool // the supplier's answer is not definitive yet
	Product         ProductNames
}

// ProductNames in the four languages (from the order's product snapshot).
type ProductNames struct{ FA, PRS, PS, EN string }

// For picks the name in lang, falling back Pashto → Dari → Persian.
func (p ProductNames) For(lang string) string {
	pick := func(v ...string) string {
		for _, s := range v {
			if strings.TrimSpace(s) != "" {
				return s
			}
		}
		return ""
	}
	switch lang {
	case "ps":
		return pick(p.PS, p.PRS, p.FA)
	case "prs":
		return pick(p.PRS, p.FA)
	case "en":
		return pick(p.EN, p.FA)
	default:
		return pick(p.FA, p.PRS)
	}
}

// Contact is identity-service's answer: where and in which language to text.
type Contact struct {
	UserID     uuid.UUID
	Phone      string
	Language   string
	SMSEnabled bool
	Status     string
}

// Skip reasons (stored and counted). A skipped SMS is not an error.
const (
	SkipHeld          = "held_for_review"
	SkipSuperseded    = "superseded"
	SkipOptedOut      = "sms_disabled"
	SkipUserInactive  = "user_not_active"
	SkipTooLate       = "too_late"
	SkipWrongUser     = "user_mismatch"
	SkipAmountDiffers = "amount_mismatch"
)

// Statuses in which each message is still true.
var stillTrue = map[Template][]string{
	TplPaymentSucceeded: {"Paid", "Processing"},
	TplPaymentFailed:    {"PaymentFailed", "Cancelled"},
	TplOrderCompleted:   {"Completed"},
	TplOrderUnderReview: {"Processing"},
	TplRefundPending:    {"RefundPending"},
	// PaymentFailed: a payment held because the bank captured another amount,
	// sent back after two people approved (M1.10). "Will be refunded because
	// the top-up failed" (refund_pending) is not true there and stays skipped.
	TplRefundCompleted: {"Refunded", "PaymentFailed"},
}

// Decide says whether n should be sent now, given the order as it is now.
// It returns "" to send, or the reason to skip. Never texting something
// untrue matters more than never missing a text: a buyer told "your top-up
// is on its way" for a refunded order, or told the wrong amount, is worse off
// than one who gets no SMS and sees the order screen.
func Decide(n Notification, o Order) string {
	// The order belongs to someone else than the event said: never text
	// either of them (it is also counted as critical by the caller).
	if n.UserID != nil && *n.UserID != o.UserID {
		return SkipWrongUser
	}
	if o.Held {
		return SkipHeld
	}
	ok := false
	for _, s := range stillTrue[n.Template] {
		ok = ok || s == o.Status
	}
	if !ok {
		return SkipSuperseded
	}
	switch n.Template {
	case TplOrderUnderReview:
		if !o.SupplierReview {
			return SkipSuperseded // resolved before the delay ran out
		}
	case TplPaymentSucceeded:
		// The paid amount must be the locked price (order-service holds the
		// order otherwise; this is the same check once more).
		if n.Amount == nil || *n.Amount != o.PayAmount {
			return SkipAmountDiffers
		}
	case TplRefundPending, TplRefundCompleted:
		// A refund is never more than what was paid, nor in another currency.
		if n.Amount == nil || n.Amount.Currency != o.PayAmount.Currency || n.Amount.Amount <= 0 ||
			n.Amount.Amount > o.PayAmount.Amount {
			return SkipAmountDiffers
		}
	}
	return ""
}

// Language picks the template language: the user's, or Persian.
func Language(lang string) string {
	switch lang {
	case "fa", "prs", "ps", "en":
		return lang
	}
	return "fa"
}

// SMSLanguage picks the SMS language: the user's if SMS in it is enabled,
// else English if enabled, else the first enabled language. Since the
// decision of 2026-12 only English SMS is enabled; the app stays in four
// languages and the other SMS texts are kept so they can be switched on.
func SMSLanguage(userLang string, enabled []string) string {
	lang := Language(userLang)
	for _, l := range enabled {
		if l == lang {
			return lang
		}
	}
	for _, l := range enabled {
		if l == "en" {
			return "en"
		}
	}
	if len(enabled) > 0 {
		return enabled[0]
	}
	return "en"
}

// OrderRef is the short order reference shown in SMS: the order number's
// sequence without leading zeros (ORD-20261219-000123 -> 123). The sequence
// is global, so the reference is unique and support can find the order by
// it. Anything that does not look like an order number is shown in full.
func OrderRef(orderNo string) string {
	parts := strings.Split(orderNo, "-")
	if len(parts) != 3 || parts[0] != "ORD" || len(parts[1]) != 8 || parts[2] == "" {
		return orderNo
	}
	for _, c := range parts[1] + parts[2] {
		if c < '0' || c > '9' {
			return orderNo
		}
	}
	ref := strings.TrimLeft(parts[2], "0")
	if ref == "" {
		return orderNo
	}
	return ref
}

// ErrRender: the text cannot be built (a bug or bad data, not transient).
var ErrRender = errors.New("cannot render message")

// Vars builds the template values. Amounts are shown in toman.
func Vars(n Notification, o Order, lang, supportPhone string) (map[string]string, error) {
	amount := o.PayAmount
	if n.Amount != nil {
		amount = *n.Amount
	}
	shown, err := Amount(amount)
	if err != nil {
		return nil, err
	}
	return map[string]string{
		"order_no":      o.OrderNo,
		"order_ref":     OrderRef(o.OrderNo),
		"amount":        shown,
		"msisdn":        mask.Phone(o.RecipientMSISDN),
		"product":       o.Product.For(lang),
		"support_phone": supportPhone,
	}, nil
}

// TemplateCurrency is the currency the message texts name ("toman").
// shortcut: texts are toman-only, so any other currency is refused; stage B2 makes texts per deployment.
const TemplateCurrency = money.IRR

// Amount shows m in display units (toman for IRR). An amount in another
// currency than the texts name, or not whole toman, is refused rather than
// rounded: an SMS never shows a different amount than was paid.
func Amount(m money.Money) (string, error) {
	if m.Currency != TemplateCurrency {
		return "", fmt.Errorf("%w: amount in %s, texts are in %s", ErrRender, m.Currency, TemplateCurrency)
	}
	s, err := money.Format(m)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrRender, err)
	}
	return s, nil
}

// Render fills {placeholders}. A placeholder without a value, or an empty
// value, is an error: a half-filled SMS is never sent.
func Render(text string, vars map[string]string) (string, error) {
	var b strings.Builder
	for {
		i := strings.IndexByte(text, '{')
		if i < 0 {
			b.WriteString(text)
			return b.String(), nil
		}
		j := strings.IndexByte(text[i:], '}')
		if j < 0 {
			return "", fmt.Errorf("%w: unclosed placeholder", ErrRender)
		}
		name := text[i+1 : i+j]
		v, ok := vars[name]
		if !ok || strings.TrimSpace(v) == "" {
			return "", fmt.Errorf("%w: no value for {%s}", ErrRender, name)
		}
		b.WriteString(text[:i])
		b.WriteString(v)
		text = text[i+j+1:]
	}
}

// gsm7 is the GSM 03.38 basic character set (the extension table is not
// used: a text that needs it is counted as Unicode, which is never fewer parts).
const gsm7 = "@£$¥èéùìòÇ\nØø\rÅåΔ_ΦΓΛΩΠΨΣΘΞÆæßÉ !\"#¤%&'()*+,-./0123456789:;<=>?¡ABCDEFGHIJKLMNOPQRSTUVWXYZÄÖÑÜ§¿abcdefghijklmnopqrstuvwxyzäöñüà"

// Parts is how many SMS a text takes: Unicode (Persian, Dari, Pashto) fits
// 70 characters in one part and 67 per part when split; GSM-7 160 and 153.
func Parts(text string) int {
	one, many := 160, 153
	for _, r := range text {
		if !strings.ContainsRune(gsm7, r) {
			one, many = 70, 67
			break
		}
	}
	n := len([]rune(text))
	if n <= one {
		return 1
	}
	return (n + many - 1) / many
}

// Backoff before the next attempt: 30s, 1m, 2m … capped at 30 minutes.
func Backoff(attempt int) time.Duration {
	d := 30 * time.Second
	for i := 1; i < attempt && d < 30*time.Minute; i++ {
		d *= 2
	}
	return min(d, 30*time.Minute)
}
