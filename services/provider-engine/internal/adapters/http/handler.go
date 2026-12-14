// Package http exposes provider-engine over REST (contracts/openapi/provider-engine.yaml).
package http

import (
	"encoding/base64"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/siavashbnd/jslmport/services/provider-engine/internal/app"
	"github.com/siavashbnd/jslmport/services/provider-engine/internal/domain"
	"github.com/siavashbnd/jslmport/shared/go/apperr"
	"github.com/siavashbnd/jslmport/shared/go/auth"
	"github.com/siavashbnd/jslmport/shared/go/httpx"
	"github.com/siavashbnd/jslmport/shared/go/idempotency"
	"github.com/siavashbnd/jslmport/shared/go/money"
)

// Service-token scopes accepted on /internal routes.
const (
	ScopeRead  = "providers:read"
	ScopeWrite = "providers:write"
	ScopeAdmin = "admin"
)

type Handler struct {
	Svc         *app.Service
	Verifier    *auth.Verifier
	Idempotency idempotency.Store
}

func (h *Handler) Routes(r chi.Router) {
	// Public: suppliers call back here. A callback only triggers a status
	// query; its signature and source are checked first.
	r.Post("/api/v1/providers/{provider}/callbacks", h.callback)

	r.Route("/internal/v1/providers", func(r chi.Router) {
		r.Use(auth.Middleware(h.Verifier, nil, auth.TypeService))
		idem := idempotency.Middleware(h.Idempotency, idempotency.Options{Scope: func(r *http.Request) string {
			return "svc:" + auth.ClaimsFrom(r.Context()).Subject + ":" + r.URL.Path
		}})
		read := auth.RequireScope(ScopeRead, ScopeWrite, ScopeAdmin)
		r.With(auth.RequireScope(ScopeWrite), idem).Post("/orders", h.submit)
		r.With(read).Get("/orders", h.list)
		r.With(read).Get("/orders/{id}", h.get)
		r.With(auth.RequireScope(ScopeAdmin), idem).Post("/orders/{id}/retry", h.retry)
		r.With(auth.RequireScope(ScopeAdmin)).Post("/orders/{id}/recheck", h.recheck)
		r.With(read).Get("/health", h.health)
		r.With(read).Get("/reconciliation/runs", h.runs)
		r.With(read).Get("/reconciliation/runs/{id}/mismatches", h.mismatches)
		r.With(auth.RequireScope(ScopeAdmin)).Post("/reconciliation/run", h.reconcile)
		r.With(read).Get("/{provider}/products", h.products)
	})
}

// ---- DTOs -------------------------------------------------------------------

type attemptDTO struct {
	ProviderCode      string                `json:"provider_code"`
	Attempt           int                   `json:"attempt"`
	RequestRef        string                `json:"request_ref"`
	Status            domain.RequestStatus  `json:"status"`
	NotSent           bool                  `json:"not_sent"`
	ProviderReference *string               `json:"provider_reference"`
	Error             *domain.SupplierError `json:"error"`
	DeliveredAmount   *money.Money          `json:"delivered_amount"`
	LatencyMS         *int                  `json:"latency_ms"`
	RequestedBy       string                `json:"requested_by"`
	Polls             int                   `json:"polls"`
	NextPollAt        *time.Time            `json:"next_poll_at"`
	EscalatedAt       *time.Time            `json:"escalated_at"`
	SentAt            *time.Time            `json:"sent_at"`
	CompletedAt       *time.Time            `json:"completed_at"`
	CreatedAt         time.Time             `json:"created_at"`
}

type orderDTO struct {
	ID                uuid.UUID             `json:"id"`
	OrderID           uuid.UUID             `json:"order_id"`
	ProductID         uuid.UUID             `json:"product_id"`
	OperatorCode      string                `json:"operator_code"`
	FaceValue         money.Money           `json:"face_value"`
	Status            domain.OrderStatus    `json:"status"`
	ProviderCode      *string               `json:"provider_code"`
	ProviderReference *string               `json:"provider_reference"`
	Error             *domain.SupplierError `json:"error"`
	CreatedAt         time.Time             `json:"created_at"`
	UpdatedAt         time.Time             `json:"updated_at"`
	Attempts          []attemptDTO          `json:"attempts"`
}

func utc(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

// toOrder leaves the recipient number out: callers already know it, and
// this service hands it out to no one (data minimisation).
func toOrder(o domain.Order, reqs []domain.Request) orderDTO {
	d := orderDTO{ID: o.ID, OrderID: o.OrderID, ProductID: o.ProductID, OperatorCode: o.OperatorCode,
		FaceValue: o.FaceValue, Status: o.Status, ProviderCode: o.ProviderCode, ProviderReference: o.ProviderReference,
		Error: o.Error, CreatedAt: o.CreatedAt.UTC(), UpdatedAt: o.UpdatedAt.UTC(), Attempts: []attemptDTO{}}
	for _, r := range reqs {
		a := attemptDTO{ProviderCode: r.ProviderCode, Attempt: r.Attempt, RequestRef: r.RequestRef, Status: r.Status,
			NotSent: r.NotSent, ProviderReference: r.ProviderReference, Error: r.Error, LatencyMS: r.LatencyMS,
			RequestedBy: r.RequestedBy, Polls: r.Polls, NextPollAt: utc(r.NextPollAt), EscalatedAt: utc(r.EscalatedAt),
			SentAt: utc(r.SentAt), CompletedAt: utc(r.CompletedAt), CreatedAt: r.CreatedAt.UTC()}
		if r.DeliveredAmount != nil {
			a.DeliveredAmount = &money.Money{Amount: *r.DeliveredAmount, Currency: o.FaceValue.Currency}
		}
		d.Attempts = append(d.Attempts, a)
	}
	return d
}

func pathID(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apperr.Write(w, r, apperr.Validation("invalid id", map[string]any{"id": "must be a UUID"}))
		return uuid.Nil, false
	}
	return id, true
}

// ---- handlers -----------------------------------------------------------------

func (h *Handler) submit(w http.ResponseWriter, r *http.Request) {
	var in app.SubmitInput
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		apperr.Write(w, r, err)
		return
	}
	o, reqs, created, err := h.Svc.Submit(r.Context(), in)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusAccepted
	}
	httpx.WriteJSON(w, status, toOrder(o, reqs))
}

func (h *Handler) get(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	o, reqs, err := h.Svc.Get(r.Context(), id)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, toOrder(o, reqs))
}

// list pages supplier orders created in [created_from, created_to) for
// reconciliation (oldest first).
func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	bad := map[string]any{}
	from, err := time.Parse(time.RFC3339, q.Get("created_from"))
	if err != nil {
		bad["created_from"] = "RFC 3339 time required"
	}
	to, err := time.Parse(time.RFC3339, q.Get("created_to"))
	if err != nil {
		bad["created_to"] = "RFC 3339 time required"
	}
	limit := 0
	if v := q.Get("limit"); v != "" {
		if limit, err = strconv.Atoi(v); err != nil || limit < 1 || limit > 500 {
			bad["limit"] = "1..500"
		}
	}
	after, err := decodeCursor(q.Get("cursor"))
	if err != nil {
		bad["cursor"] = "invalid"
	}
	if len(bad) > 0 {
		apperr.Write(w, r, apperr.Validation("invalid query", bad))
		return
	}
	items, next, err := h.Svc.List(r.Context(), from, to, after, limit)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	out := make([]orderDTO, 0, len(items))
	for _, o := range items {
		out = append(out, toOrder(o, nil))
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": out, "next_cursor": encodeCursor(next)})
}

func encodeCursor(c *app.Cursor) *string {
	if c == nil {
		return nil
	}
	s := base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(c.CreatedAt.UnixMicro(), 10) + "|" + c.ID.String()))
	return &s
}

func decodeCursor(s string) (*app.Cursor, error) {
	if s == "" {
		return nil, nil
	}
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return nil, err
	}
	ts, id, ok := strings.Cut(string(b), "|")
	if !ok {
		return nil, errors.New("invalid cursor")
	}
	us, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return nil, err
	}
	u, err := uuid.Parse(id)
	if err != nil {
		return nil, err
	}
	return &app.Cursor{CreatedAt: time.UnixMicro(us).UTC(), ID: u}, nil
}

func (h *Handler) retry(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var in app.RetryInput
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		apperr.Write(w, r, err)
		return
	}
	o, reqs, err := h.Svc.Retry(r.Context(), id, in)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusAccepted, toOrder(o, reqs))
}

func (h *Handler) recheck(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	o, reqs, err := h.Svc.Recheck(r.Context(), id)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, toOrder(o, reqs))
}

func (h *Handler) health(w http.ResponseWriter, r *http.Request) {
	items, err := h.Svc.Health(r.Context())
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (h *Handler) products(w http.ResponseWriter, r *http.Request) {
	items, err := h.Svc.Products(r.Context(), chi.URLParam(r, "provider"))
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (h *Handler) runs(w http.ResponseWriter, r *http.Request) {
	items, err := h.Svc.Runs(r.Context(), 50)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (h *Handler) mismatches(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		apperr.Write(w, r, apperr.Validation("invalid id", map[string]any{"id": "must be an integer"}))
		return
	}
	items, err := h.Svc.RunMismatches(r.Context(), id)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (h *Handler) reconcile(w http.ResponseWriter, r *http.Request) {
	var in struct {
		From    time.Time `json:"from"`
		To      time.Time `json:"to"`
		AdminID string    `json:"admin_id"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		apperr.Write(w, r, err)
		return
	}
	if in.AdminID == "" || in.From.IsZero() || !in.To.After(in.From) || in.To.Sub(in.From) > 31*24*time.Hour {
		apperr.Write(w, r, apperr.Validation("invalid reconciliation window", map[string]any{
			"window": "from < to, at most 31 days", "admin_id": "required"}))
		return
	}
	run, err := h.Svc.Reconcile(r.Context(), in.From.UTC(), in.To.UTC(), "manual", "admin:"+in.AdminID)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, run)
}

func (h *Handler) callback(w http.ResponseWriter, r *http.Request) {
	if err := h.Svc.HandleCallback(r.Context(), chi.URLParam(r, "provider"), r, httpx.ClientIP(r)); err != nil {
		apperr.Write(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"status": "acknowledged"})
}
