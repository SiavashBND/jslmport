// Package mockprovider is a simulated top-up supplier for development, tests
// and demos (CLAUDE.md §2.6). It keeps its own records (schema mockprov), so
// status queries, duplicates and reconciliation behave like a real
// supplier's. No real top-up ever happens. Production never enables it.
//
// The last four digits of the recipient number choose the behaviour of
// supplier "mock" (supplier "mock2" always succeeds, except 0008):
//
//	0001  refused at once: OPERATOR_UNAVAILABLE (retryable)
//	0002  executed, the answer is lost; status later says succeeded
//	0003  executed, the answer is lost; status later says failed
//	0004  processing; completes about 20 s later
//	0005  processing for ever (stays unknown until a person looks)
//	0006  succeeds but tops up a different amount
//	0007  the request never arrives; status says not found
//	0008  refused: INVALID_MSISDN
//	else  succeeds at once
package mockprovider

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/siavashbnd/jslmport/services/provider-engine/internal/app"
	"github.com/siavashbnd/jslmport/services/provider-engine/internal/domain"
	"github.com/siavashbnd/jslmport/shared/go/money"
)

// SignatureHeader carries hex(HMAC-SHA256(secret, body)) on callbacks.
const SignatureHeader = "X-Mock-Signature"

// ErrLostAnswer simulates a timeout after the supplier received the request.
var ErrLostAnswer = errors.New("mock supplier: connection reset after sending (answer lost)")

type Provider struct {
	DB *pgxpool.Pool
	// ProviderCode is "mock" or "mock2".
	ProviderCode string
	// Secret signs callbacks, like a real supplier's shared key.
	Secret []byte
	// ProcessingFor is how long 0004 stays processing (default 20 s).
	ProcessingFor time.Duration
	// Down makes every call fail (tests of the breaker and health).
	Down func() bool
	Now  func() time.Time
}

var _ app.Provider = (*Provider)(nil)

func (p *Provider) Code() string { return p.ProviderCode }

func (p *Provider) now() time.Time {
	if p.Now != nil {
		return p.Now().UTC()
	}
	return time.Now().UTC()
}

func (p *Provider) down() error {
	if p.Down != nil && p.Down() {
		return fmt.Errorf("mock supplier %s is down: %w", p.ProviderCode, app.ErrNotSent)
	}
	return nil
}

func scenario(code, msisdn string) string {
	if len(msisdn) < 4 {
		return ""
	}
	s := msisdn[len(msisdn)-4:]
	if code != "mock" && s != "0008" {
		return ""
	}
	return s
}

func (p *Provider) GetProducts(ctx context.Context) ([]app.ProviderProduct, error) {
	if err := p.down(); err != nil {
		return nil, err
	}
	// The mock accepts any SKU the catalog maps to it.
	return []app.ProviderProduct{}, nil
}

func (p *Provider) GetPrices(ctx context.Context) ([]app.ProviderPrice, error) {
	if err := p.down(); err != nil {
		return nil, err
	}
	return []app.ProviderPrice{}, nil
}

type record struct {
	msisdn, sku, status, reference string
	face, delivered                int64
	currency                       string
	errCode                        *string
	completeAt                     time.Time
}

func (p *Provider) CreateOrder(ctx context.Context, req app.TopupRequest) (domain.Result, error) {
	if err := p.down(); err != nil {
		return domain.Result{}, err
	}
	sc := scenario(p.ProviderCode, req.MSISDN)
	if sc == "0007" {
		return domain.Result{}, ErrLostAnswer // never reaches the supplier's books
	}
	now := p.now()
	rec := record{msisdn: req.MSISDN, sku: req.SKU, face: req.FaceValue.Amount, delivered: req.FaceValue.Amount,
		currency: req.FaceValue.Currency, status: "succeeded", completeAt: now, reference: "MP-" + randomHex(6)}
	fail := func(code string) { rec.status, rec.delivered, rec.errCode = "failed", 0, &code }
	switch sc {
	case "0001":
		fail(string(domain.ErrOperatorUnavailable))
	case "0003":
		fail(string(domain.ErrInsufficientBalance))
	case "0004":
		rec.status, rec.completeAt = "processing", now.Add(p.processingFor())
	case "0005":
		rec.status, rec.completeAt = "processing", now.AddDate(100, 0, 0)
	case "0006":
		rec.delivered = req.FaceValue.Amount / 2
	case "0008":
		fail(string(domain.ErrInvalidMSISDN))
	}
	tag, err := p.DB.Exec(ctx, `INSERT INTO mockprov.orders (provider_code, request_ref, msisdn, sku, face_amount, face_currency,
		delivered_amount, status, error_code, reference, complete_at, created_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12) ON CONFLICT (provider_code, request_ref) DO NOTHING`,
		p.ProviderCode, req.Ref, rec.msisdn, rec.sku, rec.face, rec.currency, rec.delivered, rec.status, rec.errCode,
		rec.reference, rec.completeAt, now)
	if err != nil {
		return domain.Result{}, fmt.Errorf("mock supplier: %w", err) // unknown: may have been stored
	}
	if tag.RowsAffected() == 0 {
		// Same reference again: a real supplier answers with the original
		// order (idempotent), or DUPLICATE when the details differ.
		cur, err := p.load(ctx, req.Ref)
		if err != nil {
			return domain.Result{}, err
		}
		if cur.msisdn != req.MSISDN || cur.sku != req.SKU || cur.face != req.FaceValue.Amount {
			return domain.Result{State: domain.ResultFailed, Error: &domain.SupplierError{Code: domain.ErrDuplicate,
				Message: "reference already used for another top-up"}}, nil
		}
		return p.result(cur), nil
	}
	if sc == "0002" || sc == "0003" {
		return domain.Result{}, ErrLostAnswer
	}
	return p.result(rec), nil
}

func (p *Provider) processingFor() time.Duration {
	if p.ProcessingFor > 0 {
		return p.ProcessingFor
	}
	return 20 * time.Second
}

func (p *Provider) load(ctx context.Context, ref string) (record, error) {
	var r record
	err := p.DB.QueryRow(ctx, `SELECT msisdn, sku, face_amount, face_currency, delivered_amount, status, error_code,
		reference, complete_at FROM mockprov.orders WHERE provider_code = $1 AND request_ref = $2`, p.ProviderCode, ref).
		Scan(&r.msisdn, &r.sku, &r.face, &r.currency, &r.delivered, &r.status, &r.errCode, &r.reference, &r.completeAt)
	return r, err
}

func (p *Provider) result(r record) domain.Result {
	if r.status == "processing" && !p.now().Before(r.completeAt) {
		r.status = "succeeded"
	}
	raw := map[string]any{"status": r.status, "reference": r.reference, "msisdn": r.msisdn,
		"delivered_amount": r.delivered, "currency": r.currency}
	switch r.status {
	case "succeeded":
		d := money.Money{Amount: r.delivered, Currency: r.currency}
		return domain.Result{State: domain.ResultSucceeded, Reference: r.reference, Delivered: &d, Raw: raw}
	case "processing":
		return domain.Result{State: domain.ResultProcessing, Reference: r.reference, Raw: raw}
	}
	code := domain.ErrUnknown
	if r.errCode != nil {
		code = domain.ErrorCode(*r.errCode)
		raw["error_code"] = *r.errCode
	}
	retry := code == domain.ErrOperatorUnavailable || code == domain.ErrInsufficientBalance || code == domain.ErrTimeout
	return domain.Result{State: domain.ResultFailed, Reference: r.reference, Raw: raw,
		Error: &domain.SupplierError{Code: code, Retryable: retry}}
}

func (p *Provider) GetOrderStatus(ctx context.Context, ref string) (domain.Result, error) {
	if p.Down != nil && p.Down() {
		return domain.Result{}, errors.New("mock supplier is down")
	}
	r, err := p.load(ctx, ref)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Result{State: domain.ResultNotFound, Raw: map[string]any{"status": "not_found"}}, nil
	}
	if err != nil {
		return domain.Result{}, err
	}
	return p.result(r), nil
}

func (p *Provider) CancelOrder(ctx context.Context, ref string) error {
	return errors.New("mock supplier: top-ups cannot be cancelled")
}

// Sign returns the callback signature of body (also used by tests and demos).
func (p *Provider) Sign(body []byte) string {
	m := hmac.New(sha256.New, p.Secret)
	m.Write(body)
	return hex.EncodeToString(m.Sum(nil))
}

func (p *Provider) ParseCallback(ctx context.Context, r *http.Request) (app.Callback, error) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 64<<10))
	if err != nil {
		return app.Callback{}, err
	}
	var raw map[string]any
	if err := json.Unmarshal(body, &raw); err != nil {
		return app.Callback{}, err
	}
	ref, _ := raw["request_ref"].(string)
	if strings.TrimSpace(ref) == "" {
		return app.Callback{}, errors.New("request_ref missing")
	}
	got, err := hex.DecodeString(r.Header.Get(SignatureHeader))
	valid := err == nil && len(p.Secret) > 0 && hmac.Equal(got, mustHex(p.Sign(body)))
	return app.Callback{Ref: ref, SignatureValid: valid, Raw: raw}, nil
}

func mustHex(s string) []byte {
	b, _ := hex.DecodeString(s)
	return b
}

func (p *Provider) Health(ctx context.Context) error {
	if p.Down != nil && p.Down() {
		return errors.New("mock supplier is down")
	}
	return p.DB.Ping(ctx)
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
