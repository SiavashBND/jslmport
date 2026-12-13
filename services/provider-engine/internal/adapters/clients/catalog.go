// Package clients calls catalog-service over its official API (never its
// database).
package clients

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/google/uuid"

	"github.com/siavashbnd/jslmport/services/provider-engine/internal/app"
	"github.com/siavashbnd/jslmport/shared/go/httpclient"
	"github.com/siavashbnd/jslmport/shared/go/money"
)

// TokenSource supplies service tokens (auth.ClientCredentials).
type TokenSource interface {
	Token(ctx context.Context) (string, error)
	Invalidate()
}

type Catalog struct {
	BaseURL string // http://catalog-service:8102
	HTTP    *httpclient.Client
	Tokens  TokenSource
}

var _ app.Catalog = (*Catalog)(nil)

func (c *Catalog) Product(ctx context.Context, id uuid.UUID) (*app.Product, error) {
	var d struct {
		ID           uuid.UUID   `json:"id"`
		OperatorCode string      `json:"operator_code"`
		FaceValue    money.Money `json:"face_value"`
		Status       string      `json:"status"`
	}
	status, err := c.get(ctx, "/internal/v1/catalog/products/"+id.String(), true, &d)
	if status == http.StatusNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &app.Product{ID: d.ID, OperatorCode: d.OperatorCode, FaceValue: d.FaceValue, Status: d.Status}, nil
}

func (c *Catalog) Mappings(ctx context.Context, productID uuid.UUID) ([]app.Mapping, error) {
	var d struct {
		Items []app.Mapping `json:"items"`
	}
	status, err := c.get(ctx, "/internal/v1/catalog/products/"+productID.String()+"/providers", true, &d)
	if status == http.StatusNotFound {
		return nil, nil
	}
	return d.Items, err
}

func (c *Catalog) DetectOperator(ctx context.Context, msisdn string) (string, error) {
	var op struct {
		Code   string `json:"code"`
		Active bool   `json:"active"`
	}
	status, err := c.get(ctx, "/api/v1/catalog/operators/detect?msisdn="+url.QueryEscape(msisdn), false, &op)
	if status >= 400 && status < 500 {
		return "", nil // no operator for this number
	}
	if err != nil {
		return "", err
	}
	if !op.Active {
		return "", nil
	}
	return op.Code, nil
}

// get sends one GET; with auth it carries a service token and, after a
// 401, fetches a fresh one and tries once more.
func (c *Catalog) get(ctx context.Context, path string, withAuth bool, out any) (int, error) {
	u := strings.TrimRight(c.BaseURL, "/") + path
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return 0, err
		}
		if withAuth {
			tok, err := c.Tokens.Token(ctx)
			if err != nil {
				return 0, err
			}
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		res, err := c.HTTP.Do(req)
		if err != nil {
			return 0, fmt.Errorf("catalog: %w", err)
		}
		body, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
		res.Body.Close()
		if res.StatusCode == http.StatusUnauthorized && withAuth && attempt == 0 {
			c.Tokens.Invalidate()
			continue
		}
		if res.StatusCode != http.StatusOK {
			return res.StatusCode, fmt.Errorf("catalog: unexpected status %d", res.StatusCode)
		}
		if err := json.Unmarshal(body, out); err != nil {
			return res.StatusCode, fmt.Errorf("catalog: decode: %w", err)
		}
		return res.StatusCode, nil
	}
}
