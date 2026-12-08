// Package catalogclient reads published products from catalog-service's
// public API (never its database).
package catalogclient

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"github.com/siavashbnd/jslmport/services/pricing-service/internal/app"
	"github.com/siavashbnd/jslmport/services/pricing-service/internal/domain"
	"github.com/siavashbnd/jslmport/shared/go/httpclient"
	"github.com/siavashbnd/jslmport/shared/go/money"
)

type Client struct {
	BaseURL string // e.g. http://catalog-service:8102
	HTTP    *httpclient.Client
}

var _ app.Catalog = (*Client)(nil)

type productDTO struct {
	ID           uuid.UUID   `json:"id"`
	Code         string      `json:"code"`
	Type         string      `json:"type"`
	OperatorCode string      `json:"operator_code"`
	NameFA       string      `json:"name_fa"`
	NamePRS      string      `json:"name_prs"`
	NamePS       string      `json:"name_ps"`
	NameEN       string      `json:"name_en"`
	FaceValue    money.Money `json:"face_value"`
	DataMB       *int        `json:"data_mb"`
	ValidityDays *int        `json:"validity_days"`
	Status       string      `json:"status"`
}

func (c *Client) PublishedProduct(ctx context.Context, id uuid.UUID) (*app.Product, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		strings.TrimRight(c.BaseURL, "/")+"/api/v1/catalog/products/"+id.String(), nil)
	if err != nil {
		return nil, err
	}
	res, err := c.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("catalog: %w", err)
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		_, _ = io.Copy(io.Discard, res.Body)
		return nil, nil
	default:
		return nil, fmt.Errorf("catalog: unexpected status %d", res.StatusCode)
	}
	var p productDTO
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&p); err != nil {
		return nil, fmt.Errorf("catalog: decode product: %w", err)
	}
	if p.Status != "published" || p.ID != id {
		return nil, nil
	}
	return &app.Product{
		ID: p.ID, FaceValue: p.FaceValue,
		Snapshot: domain.ProductSnapshot{
			Code: p.Code, Type: p.Type, OperatorCode: p.OperatorCode,
			NameFA: p.NameFA, NamePRS: p.NamePRS, NamePS: p.NamePS, NameEN: p.NameEN,
			DataMB: p.DataMB, ValidityDays: p.ValidityDays,
		},
	}, nil
}
