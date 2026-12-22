// Package mockgateway is a simulated bank gateway for development, tests and
// demos (CLAUDE.md §2.5). It behaves like a typical Iranian gateway: the
// merchant opens a session and gets an authority, the user pays on the
// gateway's own page, the browser comes back to the callback with
// Authority/Status, and the merchant must verify server to server.
//
// It moves no real money. Its sessions live in the separate mockgw schema;
// production never enables it (MOCK_GATEWAY_ENABLED=false).
package mockgateway

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/siavashbnd/jslmport/services/payment-service/internal/app"
	"github.com/siavashbnd/jslmport/services/payment-service/internal/domain"
	"github.com/siavashbnd/jslmport/shared/go/money"
)

const Code = "mock"

// Session statuses.
const (
	Pending   = "pending"
	Paid      = "paid"
	Declined  = "declined"
	Cancelled = "cancelled"
)

type Session struct {
	Authority   string
	Amount      money.Money
	CallbackURL string
	Description string
	Status      string
	Reference   *string
	Refunded    int64
	CreatedAt   time.Time
	ExpiresAt   time.Time
	PaidAt      *time.Time
	// Captured is set when the test paid a different amount (pay_wrong_amount).
	Captured *int64
}

// CapturedAmount is what the "bank" took: the requested amount unless the
// test chose to pay a different one.
func (s *Session) CapturedAmount() money.Money {
	if s.Captured != nil {
		return money.Money{Amount: *s.Captured, Currency: s.Amount.Currency}
	}
	return s.Amount
}

// WrongAmountDelta is how much less pay_wrong_amount captures: 1,000 toman.
const WrongAmountDelta = 10000

type Gateway struct {
	DB *pgxpool.Pool
	// PageURL is the public base URL of the payment pages, e.g.
	// http://localhost:8080/api/v1/payments/mock-gateway
	PageURL string
	// Secret signs callbacks (HMAC-SHA256), like a real gateway's merchant key.
	Secret []byte
	Now    func() time.Time
}

var _ app.Gateway = (*Gateway)(nil)

func (g *Gateway) Code() string { return Code }

func (g *Gateway) now() time.Time {
	if g.Now != nil {
		return g.Now().UTC()
	}
	return time.Now().UTC()
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Sign is the callback signature over authority and status.
func (g *Gateway) Sign(authority, status string) string {
	m := hmac.New(sha256.New, g.Secret)
	m.Write([]byte(authority + "|" + status))
	return hex.EncodeToString(m.Sum(nil))
}

func (g *Gateway) CreatePayment(ctx context.Context, req app.CreatePaymentReq) (app.CreatePaymentRes, error) {
	authority := "MOCK" + strings.ToUpper(randomHex(16))
	_, err := g.DB.Exec(ctx, `INSERT INTO mockgw.sessions (authority, amount, currency, callback_url, description, status, created_at, expires_at)
		VALUES ($1, $2, $3, $4, $5, 'pending', $6, $7)`,
		authority, req.Amount.Amount, req.Amount.Currency, req.CallbackURL, req.Description, g.now(), req.ExpiresAt)
	if err != nil {
		return app.CreatePaymentRes{}, err
	}
	return app.CreatePaymentRes{Authority: authority, RedirectURL: strings.TrimRight(g.PageURL, "/") + "/" + authority}, nil
}

func (g *Gateway) Session(ctx context.Context, authority string) (*Session, error) {
	var s Session
	err := g.DB.QueryRow(ctx, `SELECT authority, amount, currency, callback_url, description, status, reference,
		refunded, created_at, expires_at, paid_at, captured FROM mockgw.sessions WHERE authority = $1`, authority).
		Scan(&s.Authority, &s.Amount.Amount, &s.Amount.Currency, &s.CallbackURL, &s.Description, &s.Status,
			&s.Reference, &s.Refunded, &s.CreatedAt, &s.ExpiresAt, &s.PaidAt, &s.Captured)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &s, err
}

// Verify answers like a real gateway's verify call: only a paid session
// with exactly the expected amount is "paid".
func (g *Gateway) Verify(ctx context.Context, authority string, amount money.Money) (app.VerifyRes, error) {
	s, err := g.Session(ctx, authority)
	if err != nil {
		return app.VerifyRes{}, err
	}
	if s == nil {
		return app.VerifyRes{Outcome: app.VerifyNotPaid, Reason: domain.ReasonVerifyFailed, Message: "unknown authority"}, nil
	}
	switch s.Status {
	case Paid:
		// Like a real gateway, report what was actually captured; the service
		// compares it with the locked amount.
		paid := s.CapturedAmount()
		msg := ""
		if paid != amount {
			msg = "captured amount differs from the requested amount"
		}
		return app.VerifyRes{Outcome: app.VerifyPaid, Reference: *s.Reference, PaidAmount: &paid, Message: msg}, nil
	case Declined:
		return app.VerifyRes{Outcome: app.VerifyNotPaid, Reason: domain.ReasonDeclined, Message: "declined by the issuing bank"}, nil
	case Cancelled:
		return app.VerifyRes{Outcome: app.VerifyNotPaid, Reason: domain.ReasonCancelledByUser, Message: "cancelled by the user"}, nil
	}
	return app.VerifyRes{Outcome: app.VerifyPending, Message: "not paid yet"}, nil
}

// Inquire is the read-only lookup used by reconciliation (like a real
// gateway's inquiry/report endpoint): it never verifies or settles.
func (g *Gateway) Inquire(ctx context.Context, authority string) (app.InquiryRes, error) {
	s, err := g.Session(ctx, authority)
	if err != nil {
		return app.InquiryRes{}, err
	}
	if s == nil {
		return app.InquiryRes{Status: app.BankUnknown}, nil
	}
	res := app.InquiryRes{Refunded: s.Refunded}
	if s.Reference != nil {
		res.Reference = *s.Reference
	}
	switch s.Status {
	case Paid:
		res.Status, res.Amount = app.BankPaid, s.CapturedAmount()
	case Declined, Cancelled:
		res.Status = app.BankNotPaid
	default:
		res.Status = app.BankPending
	}
	return res, nil
}

func (g *Gateway) Refund(ctx context.Context, req app.RefundReq) (app.RefundRes, error) {
	var res app.RefundRes
	err := g.inTx(ctx, func(tx pgx.Tx) error {
		var ref string
		err := tx.QueryRow(ctx, `SELECT reference FROM mockgw.refunds WHERE refund_ref = $1`, req.RefundRef).Scan(&ref)
		if err == nil {
			res = app.RefundRes{Done: true, Reference: ref}
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		var status, currency string
		var amount, refunded int64
		err = tx.QueryRow(ctx, `SELECT status, coalesce(captured, amount), currency, refunded FROM mockgw.sessions WHERE authority = $1 FOR UPDATE`,
			req.Authority).Scan(&status, &amount, &currency, &refunded)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && status != Paid) {
			res = app.RefundRes{Message: "payment is not refundable"}
			return nil
		}
		if err != nil {
			return err
		}
		if currency != req.Amount.Currency || req.Amount.Amount > amount-refunded {
			res = app.RefundRes{Message: "refund exceeds the paid amount"}
			return nil
		}
		ref = "RF" + strings.ToUpper(randomHex(6))
		if _, err := tx.Exec(ctx, `INSERT INTO mockgw.refunds (refund_ref, authority, amount, reference, created_at) VALUES ($1, $2, $3, $4, $5)`,
			req.RefundRef, req.Authority, req.Amount.Amount, ref, g.now()); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE mockgw.sessions SET refunded = refunded + $2 WHERE authority = $1`, req.Authority, req.Amount.Amount); err != nil {
			return err
		}
		res = app.RefundRes{Done: true, Reference: ref}
		return nil
	})
	return res, err
}

func (g *Gateway) inTx(ctx context.Context, fn func(pgx.Tx) error) error {
	tx, err := g.DB.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// ParseCallback reads Authority, Status and Sig from the query string or a
// form body.
func (g *Gateway) ParseCallback(r *http.Request) (app.Callback, error) {
	if err := r.ParseForm(); err != nil {
		return app.Callback{}, err
	}
	raw := map[string]any{}
	for k, v := range r.Form {
		if len(v) > 0 {
			raw[k] = v[0]
		}
	}
	authority, status, sig := r.Form.Get("Authority"), r.Form.Get("Status"), r.Form.Get("Sig")
	if authority == "" || len(authority) > 64 {
		return app.Callback{}, errors.New("missing or invalid Authority")
	}
	valid := hmac.Equal([]byte(sig), []byte(g.Sign(authority, status)))
	return app.Callback{Authority: authority, SignatureValid: valid, Raw: raw}, nil
}

// Act is the user's choice on the payment page. It returns the URL to send
// the browser to, or "" when the user "closed the browser" (paid without
// returning, used to exercise the verify job).
func (g *Gateway) Act(ctx context.Context, authority, action string) (*Session, string, error) {
	status := map[string]string{"pay": Paid, "pay_no_return": Paid, "pay_wrong_amount": Paid, "decline": Declined, "cancel": Cancelled}[action]
	if status == "" {
		return nil, "", ErrUnknownAction
	}
	now := g.now()
	var ref *string
	if status == Paid {
		r := fmt.Sprintf("%d", 100000000000+now.UnixNano()%900000000000)
		ref = &r
	}
	// pay_wrong_amount: the "bank" captures 1,000 toman less than requested,
	// to exercise the hold for review (never possible with the real gateway
	// adapter, which reports what the bank says).
	wrong := action == "pay_wrong_amount"
	tag, err := g.DB.Exec(ctx, `UPDATE mockgw.sessions SET status = $2, reference = $3, paid_at = CASE WHEN $2 = 'paid' THEN $4::timestamptz END,
		captured = CASE WHEN $5 AND amount > $6 THEN amount - $6 END
		WHERE authority = $1 AND status = 'pending' AND expires_at > $4`, authority, status, ref, now, wrong, int64(WrongAmountDelta))
	if err != nil {
		return nil, "", err
	}
	s, err := g.Session(ctx, authority)
	if err != nil || s == nil {
		return s, "", err
	}
	if tag.RowsAffected() == 0 && s.Status == Pending {
		return s, "", ErrExpired
	}
	if action == "pay_no_return" {
		return s, "", nil
	}
	return s, g.CallbackURL(s), nil
}

var (
	ErrExpired       = errors.New("session expired")
	ErrUnknownAction = errors.New("unknown action")
)

// CallbackURL is where the browser returns for a finished session.
func (g *Gateway) CallbackURL(s *Session) string {
	st := "NOK"
	if s.Status == Paid {
		st = "OK"
	}
	q := url.Values{"Authority": {s.Authority}, "Status": {st}, "Sig": {g.Sign(s.Authority, st)}}
	sep := "?"
	if strings.Contains(s.CallbackURL, "?") {
		sep = "&"
	}
	return s.CallbackURL + sep + q.Encode()
}
