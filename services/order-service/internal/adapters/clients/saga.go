package clients

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/siavashbnd/jslmport/services/order-service/internal/app"
	"github.com/siavashbnd/jslmport/shared/go/apperr"
	"github.com/siavashbnd/jslmport/shared/go/httpclient"
	"github.com/siavashbnd/jslmport/shared/go/idempotency"
)

// Providers is provider-engine's internal API.
type Providers struct {
	BaseURL string // http://provider-engine:8106
	HTTP    *httpclient.Client
	Tokens  TokenSource
}

var _ app.Providers = (*Providers)(nil)

func (p *Providers) url(path string) string { return strings.TrimRight(p.BaseURL, "/") + path }

// Submit is idempotent per order at provider-engine; the key (one per
// order) makes a retried request safe as well.
func (p *Providers) Submit(ctx context.Context, req app.SupplierRequest) (*app.SupplierOrder, error) {
	body, _ := json.Marshal(map[string]any{"order_id": req.OrderID, "product_id": req.ProductID,
		"recipient_msisdn": req.RecipientMSISDN, "face_value": req.FaceValue})
	key := req.IdempotencyKey
	if key == "" {
		key = "supplier-" + req.OrderID.String()
	}
	var out app.SupplierOrder
	if _, err := tokenCall(ctx, p.HTTP, p.Tokens, "provider-engine", http.MethodPost, p.url("/internal/v1/providers/orders"),
		body, key, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Retry forwards the admin panel's own token. It is never replaced with
// order-service's token, and a refused token is not retried with another.
func (p *Providers) Retry(ctx context.Context, bearer string, id uuid.UUID, idemKey, adminID, reason string) (*app.SupplierOrder, error) {
	if bearer == "" {
		return nil, apperr.New(http.StatusForbidden, apperr.CodeForbidden, "retry needs the admin's token")
	}
	body, _ := json.Marshal(map[string]any{"admin_id": adminID, "reason": reason})
	req, err := httpclient.NewJSONRequest(ctx, http.MethodPost, p.url("/internal/v1/providers/orders/"+id.String()+"/retry"), body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set(idempotency.Header, idemKey)
	res, err := p.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("provider-engine: %w", err)
	}
	if res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden {
		res.Body.Close()
		// Definitely not accepted: the caller may not retry.
		return nil, apperr.New(http.StatusForbidden, apperr.CodeForbidden, "provider-engine refused the admin's token")
	}
	var out app.SupplierOrder
	if _, err := decode(res, &out, "provider-engine"); err != nil {
		return nil, err
	}
	return &out, nil
}

func (p *Providers) List(ctx context.Context, from, to time.Time, cursor string) ([]app.SupplierOrder, string, error) {
	var out struct {
		Items      []app.SupplierOrder `json:"items"`
		NextCursor *string             `json:"next_cursor"`
	}
	if _, err := tokenCall(ctx, p.HTTP, p.Tokens, "provider-engine", http.MethodGet,
		p.url("/internal/v1/providers/orders?"+windowQuery(from, to, cursor)), nil, "", &out); err != nil {
		return nil, "", err
	}
	return out.Items, deref(out.NextCursor), nil
}

// ListPayments pages payment-service's payments (read-only).
func (p *Payments) ListPayments(ctx context.Context, from, to time.Time, cursor string) ([]app.PaymentRecord, string, error) {
	var out struct {
		Items      []app.PaymentRecord `json:"items"`
		NextCursor *string             `json:"next_cursor"`
	}
	if _, err := tokenCall(ctx, p.HTTP, p.Tokens, "payment", http.MethodGet,
		strings.TrimRight(p.BaseURL, "/")+"/internal/v1/payments?"+windowQuery(from, to, cursor), nil, "", &out); err != nil {
		return nil, "", err
	}
	return out.Items, deref(out.NextCursor), nil
}

var _ app.PaymentLister = (*Payments)(nil)

func windowQuery(from, to time.Time, cursor string) string {
	v := url.Values{}
	v.Set("created_from", from.UTC().Format(time.RFC3339Nano))
	v.Set("created_to", to.UTC().Format(time.RFC3339Nano))
	v.Set("limit", "500")
	if cursor != "" {
		v.Set("cursor", cursor)
	}
	return v.Encode()
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
