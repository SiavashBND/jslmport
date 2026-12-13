// Package clients calls other services over their official APIs (never
// their databases): pricing-service (internal, service token) and
// catalog-service (public).
package clients

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/siavashbnd/jslmport/services/order-service/internal/app"
	"github.com/siavashbnd/jslmport/shared/go/apperr"
	"github.com/siavashbnd/jslmport/shared/go/httpclient"
	"github.com/siavashbnd/jslmport/shared/go/idempotency"
	"github.com/siavashbnd/jslmport/shared/go/money"
)

// TokenSource supplies service tokens (auth.ClientCredentials).
type TokenSource interface {
	Token(ctx context.Context) (string, error)
	Invalidate()
}

type Pricing struct {
	BaseURL string // http://pricing-service:8103
	HTTP    *httpclient.Client
	Tokens  TokenSource
}

var _ app.Pricing = (*Pricing)(nil)

type quoteDTO struct {
	ID                uuid.UUID        `json:"id"`
	UserID            uuid.UUID        `json:"user_id"`
	ProductID         uuid.UUID        `json:"product_id"`
	Product           app.QuoteProduct `json:"product"`
	FaceValue         money.Money      `json:"face_value"`
	PayAmount         money.Money      `json:"pay_amount"`
	FxRateID          uuid.UUID        `json:"fx_rate_id"`
	FxRate            string           `json:"fx_rate"`
	Breakdown         json.RawMessage  `json:"breakdown"`
	ExpiresAt         time.Time        `json:"expires_at"`
	ConsumedAt        *time.Time       `json:"consumed_at"`
	ConsumedByOrderID *uuid.UUID       `json:"consumed_by_order_id"`
}

func (d quoteDTO) toApp() *app.Quote {
	q := app.Quote(d)
	return &q
}

func (p *Pricing) Quote(ctx context.Context, id uuid.UUID) (*app.Quote, error) {
	var d quoteDTO
	status, err := p.call(ctx, http.MethodGet, "/internal/v1/pricing/quotes/"+id.String(), nil, "", &d)
	if status == http.StatusNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return d.toApp(), nil
}

func (p *Pricing) Consume(ctx context.Context, quoteID, orderID, userID uuid.UUID) (*app.Quote, error) {
	body, _ := json.Marshal(map[string]any{"order_id": orderID, "user_id": userID})
	var d quoteDTO
	// consume is idempotent on order_id, so the key lets the client retry it safely.
	if _, err := p.call(ctx, http.MethodPost, "/internal/v1/pricing/quotes/"+quoteID.String()+"/consume", body, orderID.String(), &d); err != nil {
		return nil, err
	}
	return d.toApp(), nil
}

func (p *Pricing) call(ctx context.Context, method, path string, body []byte, idemKey string, out any) (int, error) {
	return tokenCall(ctx, p.HTTP, p.Tokens, "pricing", method, strings.TrimRight(p.BaseURL, "/")+path, body, idemKey, out)
}

// tokenCall sends one request with a service token; after a 401 it fetches
// a fresh token and tries once more.
func tokenCall(ctx context.Context, hc *httpclient.Client, tokens TokenSource, peer, method, u string, body []byte, idemKey string, out any) (int, error) {
	for attempt := 0; ; attempt++ {
		tok, err := tokens.Token(ctx)
		if err != nil {
			return 0, err
		}
		req, err := httpclient.NewJSONRequest(ctx, method, u, body)
		if err != nil {
			return 0, err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		if idemKey != "" {
			req.Header.Set(idempotency.Header, idemKey)
		}
		res, err := hc.Do(req)
		if err != nil {
			return 0, fmt.Errorf("%s: %w", peer, err)
		}
		status, err := decode(res, out, peer)
		if status == http.StatusUnauthorized && attempt == 0 {
			tokens.Invalidate()
			continue
		}
		return status, err
	}
}

// Payments is payment-service's internal API.
type Payments struct {
	BaseURL string // http://payment-service:8105
	HTTP    *httpclient.Client
	Tokens  TokenSource
}

var _ app.Payments = (*Payments)(nil)

func (p *Payments) CreateIntent(ctx context.Context, req app.PaymentRequest) (*app.PaymentIntent, error) {
	in := map[string]any{"order_id": req.OrderID, "user_id": req.UserID, "amount": req.Amount, "return_url": req.ReturnURL}
	if req.Gateway != "" {
		in["gateway"] = req.Gateway
	}
	body, _ := json.Marshal(in)
	var out app.PaymentIntent
	// payment-service is idempotent per order; the key makes retries of
	// this exact request safe as well.
	key := "pay-" + req.OrderID.String() + "-" + req.Gateway
	if _, err := tokenCall(ctx, p.HTTP, p.Tokens, "payment", http.MethodPost,
		strings.TrimRight(p.BaseURL, "/")+"/internal/v1/payments/intents", body, key, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetIntent reads a payment's status (used before cancelling unpaid orders).
func (p *Payments) GetIntent(ctx context.Context, id uuid.UUID) (*app.PaymentIntent, error) {
	var out app.PaymentIntent
	if _, err := tokenCall(ctx, p.HTTP, p.Tokens, "payment", http.MethodGet,
		strings.TrimRight(p.BaseURL, "/")+"/internal/v1/payments/"+id.String(), nil, "", &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// decode reads a 2xx body into out, or turns a 4xx error body into an
// *apperr.Error with the peer's status and code.
func decode(res *http.Response, out any, peer string) (int, error) {
	defer res.Body.Close()
	body := io.LimitReader(res.Body, 1<<20)
	if res.StatusCode >= 200 && res.StatusCode < 300 {
		if err := json.NewDecoder(body).Decode(out); err != nil {
			return res.StatusCode, fmt.Errorf("%s: decode: %w", peer, err)
		}
		return res.StatusCode, nil
	}
	if res.StatusCode >= 400 && res.StatusCode < 500 && res.StatusCode != http.StatusUnauthorized && res.StatusCode != http.StatusForbidden {
		var e struct {
			Error struct {
				Code    string         `json:"code"`
				Message string         `json:"message"`
				Details map[string]any `json:"details"`
			} `json:"error"`
		}
		if json.NewDecoder(body).Decode(&e) == nil && e.Error.Code != "" {
			return res.StatusCode, apperr.New(res.StatusCode, e.Error.Code, e.Error.Message).WithDetails(e.Error.Details)
		}
	}
	_, _ = io.Copy(io.Discard, body)
	return res.StatusCode, fmt.Errorf("%s: unexpected status %d", peer, res.StatusCode)
}

type Catalog struct {
	BaseURL string // http://catalog-service:8102
	HTTP    *httpclient.Client
}

var _ app.Catalog = (*Catalog)(nil)

func (c *Catalog) DetectOperator(ctx context.Context, msisdn string) (string, error) {
	u := strings.TrimRight(c.BaseURL, "/") + "/api/v1/catalog/operators/detect?msisdn=" + url.QueryEscape(msisdn)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", err
	}
	res, err := c.HTTP.Do(req)
	if err != nil {
		return "", fmt.Errorf("catalog: %w", err)
	}
	var op struct {
		Code   string `json:"code"`
		Active bool   `json:"active"`
	}
	status, err := decode(res, &op, "catalog")
	var ae *apperr.Error
	if status == http.StatusUnprocessableEntity || status == http.StatusBadRequest || errors.As(err, &ae) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !op.Active {
		return "", nil
	}
	return op.Code, nil
}
