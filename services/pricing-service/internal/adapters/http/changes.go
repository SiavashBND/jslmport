package http

import (
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/siavashbnd/jslmport/services/pricing-service/internal/app"
	"github.com/siavashbnd/jslmport/services/pricing-service/internal/domain"
	"github.com/siavashbnd/jslmport/shared/go/apperr"
	"github.com/siavashbnd/jslmport/shared/go/httpx"
)

// Manual rate and rule changes from the admin panel: one admin requests,
// a different admin approves (contracts/openapi/pricing-service.yaml).

func (h *Handler) requestChange(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Kind    string           `json:"kind"`
		AdminID string           `json:"admin_id"`
		Reason  string           `json:"reason"`
		FxRate  *domain.FxChange `json:"fx_rate"`
		Rule    *ruleFields      `json:"rule"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		apperr.Write(w, r, err)
		return
	}
	ci := app.ChangeInput{Kind: in.Kind, AdminID: in.AdminID, Reason: in.Reason, FX: in.FxRate}
	if in.Rule != nil {
		ci.Rule = &domain.Rule{Scope: in.Rule.Scope, ScopeRef: in.Rule.ScopeRef, MarginBPS: in.Rule.MarginBPS,
			DiscountBPS: in.Rule.DiscountBPS, FixedFee: in.Rule.FixedFee, Priority: in.Rule.Priority, Active: in.Rule.Active,
			ValidFrom: in.Rule.ValidFrom, ValidUntil: in.Rule.ValidUntil}
	}
	c, err := h.Svc.RequestChange(r.Context(), ci)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusAccepted, c)
}

func changeID(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apperr.Write(w, r, apperr.Validation("invalid id", map[string]any{"id": "must be a uuid"}))
		return uuid.Nil, false
	}
	return id, true
}

func (h *Handler) getChange(w http.ResponseWriter, r *http.Request) {
	id, ok := changeID(w, r)
	if !ok {
		return
	}
	c, err := h.Svc.Change(r.Context(), id)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, c)
}

func (h *Handler) listChanges(w http.ResponseWriter, r *http.Request) {
	v := r.URL.Query()
	q := app.ChangeQuery{Status: v.Get("status"), Kind: v.Get("kind"), Limit: 50}
	bad := map[string]any{}
	if q.Status != "" && q.Status != "pending" && q.Status != "approved" && q.Status != "rejected" {
		bad["status"] = "pending, approved or rejected"
	}
	if q.Kind != "" && q.Kind != domain.ChangeFxRate && q.Kind != domain.ChangePricingRule {
		bad["kind"] = "fx_rate or pricing_rule"
	}
	if s := v.Get("cursor"); s != "" {
		u, err := uuid.Parse(s)
		if err != nil {
			bad["cursor"] = "must be a uuid"
		}
		q.Cursor = &u
	}
	if s := v.Get("limit"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 || n > 100 {
			bad["limit"] = "1..100"
		}
		q.Limit = n
	}
	if len(bad) > 0 {
		apperr.Write(w, r, apperr.Validation("invalid query", bad))
		return
	}
	items, err := h.Svc.ListChanges(r.Context(), q)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	var next *string
	if len(items) == q.Limit {
		c := items[len(items)-1].ID.String()
		next = &c
	}
	if items == nil {
		items = []app.ChangeRequest{}
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": items, "next_cursor": next})
}

func (h *Handler) decideChange(w http.ResponseWriter, r *http.Request, approve bool) {
	id, ok := changeID(w, r)
	if !ok {
		return
	}
	var in struct {
		AdminID string `json:"admin_id"`
		Reason  string `json:"reason"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		apperr.Write(w, r, err)
		return
	}
	c, err := h.Svc.DecideChange(r.Context(), id, in.AdminID, approve, in.Reason)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, c)
}

func (h *Handler) approveChange(w http.ResponseWriter, r *http.Request) { h.decideChange(w, r, true) }
func (h *Handler) rejectChange(w http.ResponseWriter, r *http.Request)  { h.decideChange(w, r, false) }
