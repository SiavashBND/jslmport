// Package http exposes payment-service over REST (contracts/openapi/payment-service.yaml).
package http

import (
	"encoding/base64"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/siavashbnd/jslmport/services/payment-service/internal/app"
	"github.com/siavashbnd/jslmport/services/payment-service/internal/domain"
	"github.com/siavashbnd/jslmport/shared/go/apperr"
	"github.com/siavashbnd/jslmport/shared/go/auth"
	"github.com/siavashbnd/jslmport/shared/go/httpx"
	"github.com/siavashbnd/jslmport/shared/go/idempotency"
	"github.com/siavashbnd/jslmport/shared/go/money"
)

// Service-token scopes accepted on /internal routes.
const (
	ScopeRead   = "payments:read"
	ScopeWrite  = "payments:write"
	ScopeRefund = "payments:refund"
	ScopeAdmin  = "admin"
)

type Handler struct {
	Svc         *app.Service
	Verifier    *auth.Verifier
	Idempotency idempotency.Store
}

func (h *Handler) Routes(r chi.Router) {
	// Public: gateways (and the user's browser) call back here. No token;
	// trust comes from the signature, the source allowlist and above all
	// the server-side verify.
	r.Get("/api/v1/payments/callbacks/{provider}", h.callback)
	r.Post("/api/v1/payments/callbacks/{provider}", h.callback)

	r.Route("/internal/v1/payments", func(r chi.Router) {
		r.Use(auth.Middleware(h.Verifier, nil, auth.TypeService))
		idem := idempotency.Middleware(h.Idempotency, idempotency.Options{Scope: func(r *http.Request) string {
			return "svc:" + auth.ClaimsFrom(r.Context()).Subject + ":" + r.URL.Path
		}})
		r.With(auth.RequireScope(ScopeWrite), idem).Post("/intents", h.createIntent)
		r.With(auth.RequireScope(ScopeRead, ScopeWrite, ScopeRefund, ScopeAdmin)).Get("/{id}", h.get)
		// Not the admin panel's scope: a person's refund goes through
		// order-service's two-person approval, never straight to the bank.
		r.With(auth.RequireScope(ScopeRefund), idem).Post("/{id}/refund", h.refund)
		read := auth.RequireScope(ScopeRead, ScopeAdmin)
		r.With(read).Get("/", h.list)
		r.With(read).Get("/reconciliation/runs", h.runs)
		r.With(read).Get("/reconciliation/runs/{run}/mismatches", h.mismatches)
		r.With(auth.RequireScope(ScopeAdmin)).Post("/reconciliation/run", h.reconcile)
	})
}

// ---- DTOs -------------------------------------------------------------------

type intentDTO struct {
	ID               uuid.UUID             `json:"id"`
	OrderID          uuid.UUID             `json:"order_id"`
	UserID           uuid.UUID             `json:"user_id"`
	Amount           money.Money           `json:"amount"`
	RefundedAmount   money.Money           `json:"refunded_amount"`
	Gateway          string                `json:"gateway"`
	Status           domain.Status         `json:"status"`
	RedirectURL      *string               `json:"redirect_url"`
	GatewayReference *string               `json:"gateway_reference"`
	FailureReason    *domain.FailureReason `json:"failure_reason"`
	ReviewReason     *domain.ReviewReason  `json:"review_reason"`
	PaidAmount       *money.Money          `json:"paid_amount"`
	ExpiresAt        time.Time             `json:"expires_at"`
	CreatedAt        time.Time             `json:"created_at"`
	VerifiedAt       *time.Time            `json:"verified_at"`
	Refunds          []refundDTO           `json:"refunds,omitempty"`
}

func toIntent(in domain.Intent) intentDTO {
	d := intentDTO{ID: in.ID, OrderID: in.OrderID, UserID: in.UserID, Amount: in.Amount,
		RefundedAmount: money.Money{Amount: in.RefundedAmount, Currency: in.Amount.Currency},
		Gateway:        in.Gateway, Status: in.Status, GatewayReference: in.GatewayReference, FailureReason: in.FailureReason,
		ExpiresAt: in.ExpiresAt.UTC(), CreatedAt: in.CreatedAt.UTC(), ReviewReason: in.ReviewReason}
	if in.PaidAmount != nil {
		d.PaidAmount = &money.Money{Amount: *in.PaidAmount, Currency: in.Amount.Currency}
	}
	if in.Status == domain.StatusRedirected {
		// Only an open session can still be paid; never hand out stale links.
		d.RedirectURL = in.RedirectURL
	}
	if in.VerifiedAt != nil {
		t := in.VerifiedAt.UTC()
		d.VerifiedAt = &t
	}
	return d
}

type refundDTO struct {
	ID               uuid.UUID           `json:"id"`
	PaymentID        uuid.UUID           `json:"payment_id"`
	RefundRef        string              `json:"refund_ref"`
	Amount           money.Money         `json:"amount"`
	Reason           string              `json:"reason"`
	Status           domain.RefundStatus `json:"status"`
	GatewayReference *string             `json:"gateway_reference"`
	FailureReason    *string             `json:"failure_reason"`
	CreatedAt        time.Time           `json:"created_at"`
	CompletedAt      *time.Time          `json:"completed_at"`
}

func toRefund(f domain.Refund) refundDTO {
	d := refundDTO{ID: f.ID, PaymentID: f.PaymentID, RefundRef: f.RefundRef, Amount: f.Amount, Reason: f.Reason,
		Status: f.Status, GatewayReference: f.GatewayReference, FailureReason: f.FailureReason, CreatedAt: f.CreatedAt.UTC()}
	if f.CompletedAt != nil {
		t := f.CompletedAt.UTC()
		d.CompletedAt = &t
	}
	return d
}

// ---- internal ---------------------------------------------------------------

func (h *Handler) createIntent(w http.ResponseWriter, r *http.Request) {
	var in struct {
		OrderID   uuid.UUID   `json:"order_id"`
		UserID    uuid.UUID   `json:"user_id"`
		Amount    money.Money `json:"amount"`
		Gateway   string      `json:"gateway"`
		ReturnURL string      `json:"return_url"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		apperr.Write(w, r, err)
		return
	}
	intent, created, err := h.Svc.CreateIntent(r.Context(), app.CreateInput{
		OrderID: in.OrderID, UserID: in.UserID, Amount: in.Amount, Gateway: in.Gateway, ReturnURL: in.ReturnURL,
	})
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
		w.Header().Set("Location", "/internal/v1/payments/"+intent.ID.String())
	}
	httpx.WriteJSON(w, status, toIntent(intent))
}

func paymentID(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apperr.Write(w, r, apperr.NotFound("payment not found"))
		return uuid.Nil, false
	}
	return id, true
}

func (h *Handler) get(w http.ResponseWriter, r *http.Request) {
	id, ok := paymentID(w, r)
	if !ok {
		return
	}
	in, refunds, err := h.Svc.Get(r.Context(), id)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	d := toIntent(in)
	d.Refunds = make([]refundDTO, 0, len(refunds))
	for _, f := range refunds {
		d.Refunds = append(d.Refunds, toRefund(f))
	}
	httpx.WriteJSON(w, http.StatusOK, d)
}

func (h *Handler) refund(w http.ResponseWriter, r *http.Request) {
	id, ok := paymentID(w, r)
	if !ok {
		return
	}
	var in struct {
		Amount money.Money `json:"amount"`
		Reason string      `json:"reason"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		apperr.Write(w, r, err)
		return
	}
	f, err := h.Svc.Refund(r.Context(), id, app.RefundInput{
		RefundRef: r.Header.Get(idempotency.Header), Amount: in.Amount, Reason: in.Reason,
	})
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusAccepted, toRefund(f))
}

// ---- public callback --------------------------------------------------------

// callback settles the payment (server-side verify) and then sends the
// browser back to the app. The status in the redirect is for display only.
func (h *Handler) callback(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	in, err := h.Svc.HandleCallback(r.Context(), chi.URLParam(r, "provider"), r, httpx.ClientIP(r))
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	u, err := url.Parse(in.ReturnURL)
	if err != nil {
		apperr.Write(w, r, apperr.Internal(err))
		return
	}
	q := u.Query()
	q.Set("payment_id", in.ID.String())
	q.Set("order_id", in.OrderID.String())
	q.Set("payment_status", resultStatus(in.Status))
	u.RawQuery = q.Encode()
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, u.String(), http.StatusFound)
}

// resultStatus is what the app's result page shows.
func resultStatus(s domain.Status) string {
	switch {
	case s.IsPaid():
		return "succeeded"
	case s == domain.StatusFailed:
		return "failed"
	case s == domain.StatusExpired:
		return "expired"
	case s == domain.StatusNeedsReview:
		return "review"
	}
	return "pending"
}

// ---- reconciliation -----------------------------------------------------------

// list pages payments created in [created_from, created_to), oldest first
// (order-service's three-way reconciliation).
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
	items, next, err := h.Svc.ListPayments(r.Context(), from, to, after, limit)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	out := make([]intentDTO, 0, len(items))
	for _, in := range items {
		out = append(out, toIntent(in))
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": out, "next_cursor": encodeCursor(next)})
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
	id, err := strconv.ParseInt(chi.URLParam(r, "run"), 10, 64)
	if err != nil {
		apperr.Write(w, r, apperr.Validation("invalid run id", map[string]any{"run": "must be an integer"}))
		return
	}
	items, err := h.Svc.RunMismatches(r.Context(), id)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": items})
}

// reconcile runs a manual bank reconciliation (admin).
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
	if strings.TrimSpace(in.AdminID) == "" {
		apperr.Write(w, r, apperr.Validation("admin_id is required", map[string]any{"admin_id": "required"}))
		return
	}
	run, err := h.Svc.ReconcileBank(r.Context(), in.From.UTC(), in.To.UTC(), "manual", strings.TrimSpace(in.AdminID))
	if err != nil && run.ID == 0 {
		apperr.Write(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, run)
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
