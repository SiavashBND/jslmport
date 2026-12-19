// Package clients calls order-service and identity-service with
// notification-service's own service token.
package clients

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"github.com/siavashbnd/jslmport/services/notification-service/internal/app"
	"github.com/siavashbnd/jslmport/services/notification-service/internal/domain"
	"github.com/siavashbnd/jslmport/shared/go/apperr"
	"github.com/siavashbnd/jslmport/shared/go/httpclient"
	"github.com/siavashbnd/jslmport/shared/go/money"
)

// TokenSource is auth.ClientCredentials.
type TokenSource interface {
	Token(ctx context.Context) (string, error)
	Invalidate()
}

// Orders is order-service's internal API (scope orders:read).
type Orders struct {
	BaseURL string // http://order-service:8104
	HTTP    *httpclient.Client
	Tokens  TokenSource
}

var _ app.Orders = (*Orders)(nil)

type orderDTO struct {
	ID              uuid.UUID   `json:"id"`
	OrderNo         string      `json:"order_no"`
	UserID          uuid.UUID   `json:"user_id"`
	Status          string      `json:"status"`
	RecipientMSISDN string      `json:"recipient_msisdn"`
	PayAmount       money.Money `json:"pay_amount"`
	UnderReview     bool        `json:"under_review"`
	Review          *struct {
		HeldReason     *string `json:"held_reason"`
		SupplierReview *string `json:"supplier_review"`
	} `json:"review"`
	Product struct {
		NameFA  string `json:"name_fa"`
		NamePRS string `json:"name_prs"`
		NamePS  string `json:"name_ps"`
		NameEN  string `json:"name_en"`
	} `json:"product_snapshot"`
}

func (c *Orders) Get(ctx context.Context, id uuid.UUID) (domain.Order, error) {
	var d orderDTO
	if err := call(ctx, c.HTTP, c.Tokens, "order-service", strings.TrimRight(c.BaseURL, "/")+"/internal/v1/orders/"+id.String(), &d); err != nil {
		return domain.Order{}, err
	}
	if d.ID != id {
		return domain.Order{}, fmt.Errorf("order-service: answered for order %s, asked %s", d.ID, id)
	}
	o := domain.Order{ID: d.ID, OrderNo: d.OrderNo, UserID: d.UserID, Status: d.Status, RecipientMSISDN: d.RecipientMSISDN,
		PayAmount: d.PayAmount, Product: domain.ProductNames{FA: d.Product.NameFA, PRS: d.Product.NamePRS, PS: d.Product.NamePS, EN: d.Product.NameEN}}
	switch {
	case d.Review != nil:
		o.Held, o.SupplierReview = d.Review.HeldReason != nil, d.Review.SupplierReview != nil
	case d.UnderReview:
		// Without the internal review details, treat "under review" as held:
		// say nothing rather than something possibly untrue.
		o.Held = true
	}
	return o, nil
}

// Identity is identity-service's internal API (scope users:contact).
type Identity struct {
	BaseURL string // http://identity-service:8101
	HTTP    *httpclient.Client
	Tokens  TokenSource
}

var _ app.Contacts = (*Identity)(nil)

func (c *Identity) Contact(ctx context.Context, userID uuid.UUID) (domain.Contact, error) {
	var d struct {
		UserID     uuid.UUID `json:"user_id"`
		Phone      string    `json:"phone"`
		Language   string    `json:"language"`
		SMSEnabled bool      `json:"sms_enabled"`
		Status     string    `json:"status"`
	}
	if err := call(ctx, c.HTTP, c.Tokens, "identity-service", strings.TrimRight(c.BaseURL, "/")+"/internal/v1/users/"+userID.String()+"/contact", &d); err != nil {
		return domain.Contact{}, err
	}
	if d.Phone == "" {
		return domain.Contact{}, fmt.Errorf("identity-service: no phone for user")
	}
	return domain.Contact(d), nil
}

// call GETs u with the service token, renewing it once on 401.
func call(ctx context.Context, hc *httpclient.Client, tokens TokenSource, peer, u string, out any) error {
	for attempt := 0; ; attempt++ {
		tok, err := tokens.Token(ctx)
		if err != nil {
			return fmt.Errorf("%s: token: %w", peer, err)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		res, err := hc.Do(req)
		if err != nil {
			return fmt.Errorf("%s: %w", peer, err)
		}
		if res.StatusCode == http.StatusUnauthorized && attempt == 0 {
			_, _ = io.Copy(io.Discard, res.Body)
			res.Body.Close()
			tokens.Invalidate()
			continue
		}
		return decode(res, out, peer)
	}
}

func decode(res *http.Response, out any, peer string) error {
	defer res.Body.Close()
	body := io.LimitReader(res.Body, 1<<20)
	switch res.StatusCode {
	case http.StatusOK:
		if err := json.NewDecoder(body).Decode(out); err != nil {
			return fmt.Errorf("%s: decode: %w", peer, err)
		}
		return nil
	case http.StatusNotFound:
		return apperr.NotFound(peer + ": not found")
	default:
		_, _ = io.Copy(io.Discard, body)
		return fmt.Errorf("%s: unexpected status %d", peer, res.StatusCode)
	}
}
