// Package http exposes catalog-service over REST (contracts/openapi/catalog-service.yaml).
package http

import (
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/siavashbnd/jslmport/services/catalog-service/internal/app"
	"github.com/siavashbnd/jslmport/services/catalog-service/internal/domain"
	"github.com/siavashbnd/jslmport/shared/go/apperr"
	"github.com/siavashbnd/jslmport/shared/go/auth"
	"github.com/siavashbnd/jslmport/shared/go/httpx"
	"github.com/siavashbnd/jslmport/shared/go/money"
)

// Service-token scopes accepted on /internal routes.
const (
	ScopeRead  = "catalog:read"
	ScopeWrite = "catalog:write"
	ScopeAdmin = "admin"
)

type Handler struct {
	Svc      *app.Service
	Verifier *auth.Verifier
}

func (h *Handler) Routes(r chi.Router) {
	r.Get("/api/v1/catalog/categories", h.categories)
	r.Get("/api/v1/catalog/operators", h.operators)
	r.Get("/api/v1/catalog/operators/detect", h.detect)
	r.Get("/api/v1/catalog/products", h.listProducts)
	r.Get("/api/v1/catalog/products/{id}", h.getProduct)

	r.Route("/internal/v1/catalog", func(r chi.Router) {
		r.Use(auth.Middleware(h.Verifier, nil, auth.TypeService))
		r.With(auth.RequireScope(ScopeRead, ScopeWrite, ScopeAdmin)).Get("/products/{id}", h.getProductInternal)
		r.With(auth.RequireScope(ScopeRead, ScopeWrite, ScopeAdmin)).Get("/products/{id}/providers", h.listMappings)
		r.With(auth.RequireScope(ScopeWrite, ScopeAdmin)).Post("/products", h.createProduct)
		r.With(auth.RequireScope(ScopeWrite, ScopeAdmin)).Put("/products/{id}", h.updateProduct)
		r.With(auth.RequireScope(ScopeWrite, ScopeAdmin)).Put("/products/{id}/providers", h.replaceMappings)
	})
}

// ---- DTOs -------------------------------------------------------------------

type categoryDTO struct {
	ID       uuid.UUID  `json:"id"`
	Slug     string     `json:"slug"`
	NameFA   string     `json:"name_fa"`
	NamePRS  string     `json:"name_prs"`
	NamePS   string     `json:"name_ps"`
	NameEN   string     `json:"name_en"`
	ParentID *uuid.UUID `json:"parent_id"`
}

type operatorDTO struct {
	ID             uuid.UUID `json:"id"`
	Code           string    `json:"code"`
	Name           string    `json:"name"`
	CountryCode    string    `json:"country_code"`
	MSISDNPrefixes []string  `json:"msisdn_prefixes"`
	LogoURL        string    `json:"logo_url,omitempty"`
	Active         bool      `json:"active"`
}

func toOperator(o domain.Operator) operatorDTO {
	return operatorDTO{ID: o.ID, Code: o.Code, Name: o.Name, CountryCode: o.CountryCode,
		MSISDNPrefixes: o.MSISDNPrefixes, LogoURL: o.LogoURL, Active: o.Active}
}

type productDTO struct {
	ID           uuid.UUID      `json:"id"`
	Code         string         `json:"code"`
	CategoryID   uuid.UUID      `json:"category_id"`
	OperatorID   uuid.UUID      `json:"operator_id"`
	OperatorCode string         `json:"operator_code"`
	Type         string         `json:"type"`
	NameFA       string         `json:"name_fa"`
	NamePRS      string         `json:"name_prs"`
	NamePS       string         `json:"name_ps"`
	NameEN       string         `json:"name_en"`
	FaceValue    money.Money    `json:"face_value"`
	DataMB       *int           `json:"data_mb"`
	ValidityDays *int           `json:"validity_days"`
	Status       string         `json:"status"`
	Attributes   map[string]any `json:"attributes"`
	CreatedAt    time.Time      `json:"created_at"`
	UpdatedAt    time.Time      `json:"updated_at"`
}

func toProduct(p domain.Product) productDTO {
	attrs := p.Attributes
	if attrs == nil {
		attrs = map[string]any{}
	}
	return productDTO{ID: p.ID, Code: p.Code, CategoryID: p.CategoryID, OperatorID: p.OperatorID,
		OperatorCode: p.OperatorCode, Type: p.Type, NameFA: p.Names.FA, NamePRS: p.Names.PRS, NamePS: p.Names.PS, NameEN: p.Names.EN,
		FaceValue: p.FaceValue, DataMB: p.DataMB, ValidityDays: p.ValidityDays, Status: p.Status,
		Attributes: attrs, CreatedAt: p.CreatedAt.UTC(), UpdatedAt: p.UpdatedAt.UTC()}
}

type productInput struct {
	Code         string         `json:"code"`
	CategoryID   uuid.UUID      `json:"category_id"`
	OperatorID   uuid.UUID      `json:"operator_id"`
	Type         string         `json:"type"`
	NameFA       string         `json:"name_fa"`
	NamePRS      string         `json:"name_prs"`
	NamePS       string         `json:"name_ps"`
	NameEN       string         `json:"name_en"`
	FaceValue    money.Money    `json:"face_value"`
	DataMB       *int           `json:"data_mb"`
	ValidityDays *int           `json:"validity_days"`
	Status       string         `json:"status"`
	Attributes   map[string]any `json:"attributes"`
}

func (in productInput) domain() (domain.Product, error) {
	details := map[string]any{}
	if in.CategoryID == uuid.Nil {
		details["category_id"] = "required"
	}
	if in.OperatorID == uuid.Nil {
		details["operator_id"] = "required"
	}
	if len(details) > 0 {
		return domain.Product{}, apperr.Validation("invalid product", details)
	}
	return domain.Product{
		Code: in.Code, CategoryID: in.CategoryID, OperatorID: in.OperatorID, Type: in.Type,
		Names:     domain.Names{FA: in.NameFA, PRS: in.NamePRS, PS: in.NamePS, EN: in.NameEN},
		FaceValue: in.FaceValue, DataMB: in.DataMB, ValidityDays: in.ValidityDays,
		Status: in.Status, Attributes: in.Attributes,
	}, nil
}

type mappingDTO struct {
	ProviderCode string `json:"provider_code"`
	ProviderSKU  string `json:"provider_sku"`
	Priority     int    `json:"priority"`
	Active       bool   `json:"active"`
}

func toMappings(ms []domain.ProviderMapping) []mappingDTO {
	out := make([]mappingDTO, 0, len(ms))
	for _, m := range ms {
		out = append(out, mappingDTO(m))
	}
	return out
}

type items[T any] struct {
	Items []T `json:"items"`
}

// ---- public -----------------------------------------------------------------

// Public read models change rarely; let clients and the gateway reuse them briefly.
func publicCache(w http.ResponseWriter) { w.Header().Set("Cache-Control", "public, max-age=60") }

func (h *Handler) categories(w http.ResponseWriter, r *http.Request) {
	cs, err := h.Svc.Categories(r.Context())
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	out := make([]categoryDTO, 0, len(cs))
	for _, c := range cs {
		out = append(out, categoryDTO{ID: c.ID, Slug: c.Slug, NameFA: c.Names.FA, NamePRS: c.Names.PRS, NamePS: c.Names.PS, NameEN: c.Names.EN, ParentID: c.ParentID})
	}
	publicCache(w)
	httpx.WriteJSON(w, http.StatusOK, items[categoryDTO]{out})
}

func (h *Handler) operators(w http.ResponseWriter, r *http.Request) {
	ops, err := h.Svc.Operators(r.Context(), r.URL.Query().Get("country"))
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	out := make([]operatorDTO, 0, len(ops))
	for _, o := range ops {
		out = append(out, toOperator(o))
	}
	publicCache(w)
	httpx.WriteJSON(w, http.StatusOK, items[operatorDTO]{out})
}

func (h *Handler) detect(w http.ResponseWriter, r *http.Request) {
	op, err := h.Svc.DetectOperator(r.Context(), r.URL.Query().Get("msisdn"))
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, toOperator(op))
}

func (h *Handler) listProducts(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	in := app.ListInput{OperatorCode: q.Get("operator"), Type: q.Get("type"), Cursor: q.Get("cursor")}
	if s := q.Get("limit"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil {
			apperr.Write(w, r, apperr.Validation("invalid query", map[string]any{"limit": "must be an integer"}))
			return
		}
		in.Limit = n
	}
	page, err := h.Svc.ListProducts(r.Context(), in)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	out := make([]productDTO, 0, len(page.Items))
	for _, p := range page.Items {
		out = append(out, toProduct(p))
	}
	publicCache(w)
	httpx.WriteJSON(w, http.StatusOK, struct {
		Items      []productDTO `json:"items"`
		NextCursor *string      `json:"next_cursor"`
	}{out, page.NextCursor})
}

func productID(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apperr.Write(w, r, apperr.NotFound("product not found"))
		return uuid.Nil, false
	}
	return id, true
}

func (h *Handler) getProduct(w http.ResponseWriter, r *http.Request) {
	id, ok := productID(w, r)
	if !ok {
		return
	}
	p, err := h.Svc.Product(r.Context(), id)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	publicCache(w)
	httpx.WriteJSON(w, http.StatusOK, toProduct(p))
}

// ---- internal ---------------------------------------------------------------

func (h *Handler) getProductInternal(w http.ResponseWriter, r *http.Request) {
	id, ok := productID(w, r)
	if !ok {
		return
	}
	p, err := h.Svc.ProductAnyStatus(r.Context(), id)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, toProduct(p))
}

func (h *Handler) createProduct(w http.ResponseWriter, r *http.Request) {
	var in productInput
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		apperr.Write(w, r, err)
		return
	}
	p, err := in.domain()
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	created, err := h.Svc.CreateProduct(r.Context(), p)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	w.Header().Set("Location", "/internal/v1/catalog/products/"+created.ID.String())
	httpx.WriteJSON(w, http.StatusCreated, toProduct(created))
}

func (h *Handler) updateProduct(w http.ResponseWriter, r *http.Request) {
	id, ok := productID(w, r)
	if !ok {
		return
	}
	var in productInput
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		apperr.Write(w, r, err)
		return
	}
	p, err := in.domain()
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	updated, err := h.Svc.UpdateProduct(r.Context(), id, p)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, toProduct(updated))
}

func (h *Handler) listMappings(w http.ResponseWriter, r *http.Request) {
	id, ok := productID(w, r)
	if !ok {
		return
	}
	ms, err := h.Svc.ProviderMappings(r.Context(), id)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, items[mappingDTO]{toMappings(ms)})
}

func (h *Handler) replaceMappings(w http.ResponseWriter, r *http.Request) {
	id, ok := productID(w, r)
	if !ok {
		return
	}
	var in items[mappingDTO]
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		apperr.Write(w, r, err)
		return
	}
	ms := make([]domain.ProviderMapping, 0, len(in.Items))
	for _, m := range in.Items {
		ms = append(ms, domain.ProviderMapping(m))
	}
	out, err := h.Svc.ReplaceProviderMappings(r.Context(), id, ms)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, items[mappingDTO]{toMappings(out)})
}
