// Package http exposes pricing-service over REST (contracts/openapi/pricing-service.yaml).
package http

import (
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/siavashbnd/jslmport/services/pricing-service/internal/app"
	"github.com/siavashbnd/jslmport/services/pricing-service/internal/domain"
	"github.com/siavashbnd/jslmport/shared/go/apperr"
	"github.com/siavashbnd/jslmport/shared/go/auth"
	"github.com/siavashbnd/jslmport/shared/go/httpx"
	"github.com/siavashbnd/jslmport/shared/go/money"
)

// Service-token scopes accepted on /internal routes.
const (
	ScopeRead    = "pricing:read"
	ScopeWrite   = "pricing:write"
	ScopeConsume = "pricing:consume" // order-service
	ScopeAdmin   = "admin"
)

type Handler struct {
	Svc      *app.Service
	Verifier *auth.Verifier
}

func (h *Handler) Routes(r chi.Router) {
	r.Get("/api/v1/pricing/rates", h.rates)
	r.With(auth.Middleware(h.Verifier, nil)).Post("/api/v1/pricing/quote", h.createQuote)

	r.Route("/internal/v1/pricing", func(r chi.Router) {
		r.Use(auth.Middleware(h.Verifier, nil, auth.TypeService))
		r.With(auth.RequireScope(ScopeRead, ScopeConsume, ScopeAdmin)).Get("/quotes/{id}", h.getQuote)
		r.With(auth.RequireScope(ScopeConsume, ScopeAdmin)).Post("/quotes/{id}/consume", h.consume)
		// Direct writes are for automated feeds and seeding only (pricing:write).
		// People change rates and rules through two-person change requests:
		// the admin panel's scope cannot write directly.
		r.With(auth.RequireScope(ScopeWrite)).Post("/rates", h.createRate)
		r.With(auth.RequireScope(ScopeRead, ScopeWrite, ScopeAdmin)).Get("/rules", h.listRules)
		r.With(auth.RequireScope(ScopeWrite)).Post("/rules", h.createRule)
		r.With(auth.RequireScope(ScopeAdmin)).Post("/changes", h.requestChange)
		r.With(auth.RequireScope(ScopeAdmin)).Get("/changes", h.listChanges)
		r.With(auth.RequireScope(ScopeAdmin)).Get("/changes/{id}", h.getChange)
		r.With(auth.RequireScope(ScopeAdmin)).Post("/changes/{id}/approve", h.approveChange)
		r.With(auth.RequireScope(ScopeAdmin)).Post("/changes/{id}/reject", h.rejectChange)
	})
}

// ---- DTOs -------------------------------------------------------------------

type rateDTO struct {
	ID         uuid.UUID `json:"id"`
	Base       string    `json:"base"`
	Quote      string    `json:"quote"`
	Rate       string    `json:"rate"`
	Source     string    `json:"source"`
	RecordedAt time.Time `json:"recorded_at"`
	ValidFrom  time.Time `json:"valid_from"`
	ValidUntil time.Time `json:"valid_until"`
	CreatedBy  string    `json:"created_by"`
}

func toRate(r domain.FxRate) rateDTO {
	return rateDTO{ID: r.ID, Base: r.Base, Quote: r.Quote, Rate: r.Rate, Source: r.Source,
		RecordedAt: r.RecordedAt.UTC(), ValidFrom: r.ValidFrom.UTC(), ValidUntil: r.ValidUntil.UTC(), CreatedBy: r.CreatedBy}
}

type ruleFields struct {
	Scope       string       `json:"scope"`
	ScopeRef    *string      `json:"scope_ref"`
	MarginBPS   int          `json:"margin_bps"`
	DiscountBPS int          `json:"discount_bps"`
	FixedFee    *money.Money `json:"fixed_fee,omitempty"`
	Priority    int          `json:"priority"`
	Active      bool         `json:"active"`
	ValidFrom   time.Time    `json:"valid_from"`
	ValidUntil  *time.Time   `json:"valid_until"`
}

type ruleDTO struct {
	ID uuid.UUID `json:"id"`
	ruleFields
}

func toRule(r domain.Rule) ruleDTO {
	f := ruleFields{Scope: r.Scope, ScopeRef: r.ScopeRef, MarginBPS: r.MarginBPS, DiscountBPS: r.DiscountBPS,
		FixedFee: r.FixedFee, Priority: r.Priority, Active: r.Active, ValidFrom: r.ValidFrom.UTC()}
	if r.ValidUntil != nil {
		u := r.ValidUntil.UTC()
		f.ValidUntil = &u
	}
	return ruleDTO{ID: r.ID, ruleFields: f}
}

type quoteDTO struct {
	ID                uuid.UUID              `json:"id"`
	UserID            uuid.UUID              `json:"user_id"`
	ProductID         uuid.UUID              `json:"product_id"`
	Product           domain.ProductSnapshot `json:"product"`
	FaceValue         money.Money            `json:"face_value"`
	PayAmount         money.Money            `json:"pay_amount"`
	FxRateID          uuid.UUID              `json:"fx_rate_id"`
	FxRate            string                 `json:"fx_rate"`
	Breakdown         domain.Breakdown       `json:"breakdown"`
	ExpiresAt         time.Time              `json:"expires_at"`
	ConsumedAt        *time.Time             `json:"consumed_at"`
	ConsumedByOrderID *uuid.UUID             `json:"consumed_by_order_id"`
	CreatedAt         time.Time              `json:"created_at"`
}

func toQuote(q domain.Quote) quoteDTO {
	d := quoteDTO{ID: q.ID, UserID: q.UserID, ProductID: q.ProductID, Product: q.Product, FaceValue: q.FaceValue,
		PayAmount: q.PayAmount, FxRateID: q.FxRateID, FxRate: q.FxRate, Breakdown: q.Breakdown,
		ExpiresAt: q.ExpiresAt.UTC(), ConsumedByOrderID: q.ConsumedByOrderID, CreatedAt: q.CreatedAt.UTC()}
	if q.ConsumedAt != nil {
		c := q.ConsumedAt.UTC()
		d.ConsumedAt = &c
	}
	return d
}

// ---- handlers ---------------------------------------------------------------

func (h *Handler) rates(w http.ResponseWriter, r *http.Request) {
	rs, err := h.Svc.CurrentRates(r.Context())
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	out := make([]rateDTO, 0, len(rs))
	for _, x := range rs {
		out = append(out, toRate(x))
	}
	w.Header().Set("Cache-Control", "public, max-age=30")
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": out})
}

func (h *Handler) createQuote(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ProductID   uuid.UUID `json:"product_id"`
		PayCurrency string    `json:"pay_currency"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		apperr.Write(w, r, err)
		return
	}
	if in.ProductID == uuid.Nil || in.PayCurrency == "" {
		apperr.Write(w, r, apperr.Validation("invalid quote request", map[string]any{"product_id": "required", "pay_currency": "required"}))
		return
	}
	userID, err := uuid.Parse(auth.ClaimsFrom(r.Context()).Subject)
	if err != nil {
		apperr.Write(w, r, apperr.Unauthorized("token subject is not a user"))
		return
	}
	q, err := h.Svc.CreateQuote(r.Context(), userID, in.ProductID, in.PayCurrency)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	httpx.WriteJSON(w, http.StatusCreated, toQuote(q))
}

func quoteID(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apperr.Write(w, r, apperr.NotFound("quote not found"))
		return uuid.Nil, false
	}
	return id, true
}

func (h *Handler) getQuote(w http.ResponseWriter, r *http.Request) {
	id, ok := quoteID(w, r)
	if !ok {
		return
	}
	q, err := h.Svc.Quote(r.Context(), id)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, toQuote(q))
}

func (h *Handler) consume(w http.ResponseWriter, r *http.Request) {
	id, ok := quoteID(w, r)
	if !ok {
		return
	}
	var in struct {
		OrderID uuid.UUID `json:"order_id"`
		UserID  uuid.UUID `json:"user_id"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		apperr.Write(w, r, err)
		return
	}
	if in.OrderID == uuid.Nil || in.UserID == uuid.Nil {
		apperr.Write(w, r, apperr.Validation("invalid consume request", map[string]any{"order_id": "required", "user_id": "required"}))
		return
	}
	q, err := h.Svc.ConsumeQuote(r.Context(), id, in.OrderID, in.UserID)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, toQuote(q))
}

func actor(r *http.Request) string {
	if c := auth.ClaimsFrom(r.Context()); c != nil {
		return c.Subject
	}
	return "unknown"
}

func (h *Handler) createRate(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Base       string    `json:"base"`
		Quote      string    `json:"quote"`
		Rate       string    `json:"rate"`
		Source     string    `json:"source"`
		ValidFrom  time.Time `json:"valid_from"`
		ValidUntil time.Time `json:"valid_until"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		apperr.Write(w, r, err)
		return
	}
	rate, err := h.Svc.CreateRate(r.Context(), domain.FxRate{
		Base: in.Base, Quote: in.Quote, Rate: in.Rate, Source: in.Source, ValidFrom: in.ValidFrom, ValidUntil: in.ValidUntil,
	}, actor(r))
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusCreated, toRate(rate))
}

func (h *Handler) listRules(w http.ResponseWriter, r *http.Request) {
	rs, err := h.Svc.Rules(r.Context())
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	out := make([]ruleDTO, 0, len(rs))
	for _, x := range rs {
		out = append(out, toRule(x))
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": out})
}

func (h *Handler) createRule(w http.ResponseWriter, r *http.Request) {
	var in ruleFields
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		apperr.Write(w, r, err)
		return
	}
	rule, err := h.Svc.CreateRule(r.Context(), domain.Rule{
		Scope: in.Scope, ScopeRef: in.ScopeRef, MarginBPS: in.MarginBPS, DiscountBPS: in.DiscountBPS,
		FixedFee: in.FixedFee, Priority: in.Priority, Active: in.Active, ValidFrom: in.ValidFrom, ValidUntil: in.ValidUntil,
	}, actor(r))
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusCreated, toRule(rule))
}
