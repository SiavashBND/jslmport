package mockgateway

import (
	_ "embed"
	"errors"
	"html/template"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"

	"github.com/siavashbnd/jslmport/shared/go/money"
)

// Pages serves the simulated bank's payment page:
//
//	GET  {base}/{authority}   the page
//	POST {base}/{authority}   the user's choice (action=pay|decline|cancel|pay_no_return)
type Pages struct {
	G   *Gateway
	Log *slog.Logger
}

func (p *Pages) Routes(r chi.Router, base string) {
	r.Get(base+"/{authority}", p.show)
	r.Post(base+"/{authority}", p.act)
}

type pageData struct {
	Authority string
	Amount    string // in display units, e.g. "125,000"
	Unit      string // "تومان" for IRR, else the currency code
	Status    string
	Message   string
	ReturnURL string
	Reference string
}

func secure(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Frame-Options", "DENY")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; font-src 'self'; form-action 'self'; frame-ancestors 'none'")
}

func (p *Pages) show(w http.ResponseWriter, r *http.Request) {
	s, err := p.G.Session(r.Context(), chi.URLParam(r, "authority"))
	if err != nil {
		p.Log.ErrorContext(r.Context(), "mock gateway: load session", "error", err)
		http.Error(w, "error", http.StatusInternalServerError)
		return
	}
	secure(w)
	if s == nil {
		w.WriteHeader(http.StatusNotFound)
		_ = page.Execute(w, pageData{Status: "missing", Message: "این جلسه پرداخت پیدا نشد."})
		return
	}
	d := pageData{Authority: s.Authority, Status: s.Status}
	d.Amount, d.Unit = shown(s.Amount)
	switch {
	case s.Status == Pending && !p.G.now().Before(s.ExpiresAt):
		d.Status, d.Message = "expired", "مهلت پرداخت این سفارش تمام شده است."
	case s.Status != Pending:
		// Already decided: offer the way back (a repeated callback is harmless).
		d.ReturnURL = p.G.CallbackURL(s)
		d.Message = map[string]string{Paid: "این مبلغ قبلاً پرداخت شده است.", Declined: "این پرداخت قبلاً رد شده است.",
			Cancelled: "این پرداخت قبلاً لغو شده است."}[s.Status]
	}
	_ = page.Execute(w, d)
}

func (p *Pages) act(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	s, next, err := p.G.Act(r.Context(), chi.URLParam(r, "authority"), r.PostForm.Get("action"))
	secure(w)
	switch {
	case errors.Is(err, ErrExpired):
		w.WriteHeader(http.StatusGone)
		_ = page.Execute(w, pageData{Status: "expired", Message: "مهلت پرداخت این سفارش تمام شده است."})
		return
	case errors.Is(err, ErrUnknownAction):
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	case err != nil:
		p.Log.ErrorContext(r.Context(), "mock gateway: act", "error", err)
		http.Error(w, "error", http.StatusInternalServerError)
		return
	case s == nil:
		w.WriteHeader(http.StatusNotFound)
		_ = page.Execute(w, pageData{Status: "missing", Message: "این جلسه پرداخت پیدا نشد."})
		return
	}
	if next == "" {
		// "Paid, then closed the browser": no callback reaches the shop.
		d := pageData{Status: "closed", Message: "پرداخت انجام شد، ولی فرض کنید مرورگر بسته شد و به فروشگاه برنگشتید."}
		d.Amount, d.Unit = shown(s.Amount)
		if s.Reference != nil {
			d.Reference = *s.Reference
		}
		_ = page.Execute(w, d)
		return
	}
	// next is the callback URL stored when the merchant opened the session.
	http.Redirect(w, r, next, http.StatusSeeOther) //nolint:gosec // G710: not user-controlled
}

// shown is the amount and unit the page displays. An amount the page cannot
// show exactly (not whole toman) is shown in its smallest unit instead of rounded.
func shown(m money.Money) (string, string) {
	if s, err := money.Format(m); err == nil {
		if m.Currency == money.IRR {
			return s, "تومان"
		}
		return s, m.Currency
	}
	return strconv.FormatInt(m.Amount, 10), m.Currency
}

// page.html holds Persian text (with zero-width non-joiners), so it lives
// in its own file.
//
//go:embed page.html
var pageHTML string

var page = template.Must(template.New("page").Parse(pageHTML))
