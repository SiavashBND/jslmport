// Package http exposes order-service over REST (contracts/openapi/order-service.yaml).
package http

import (
	"encoding/base64"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/siavashbnd/jslmport/services/order-service/internal/app"
	"github.com/siavashbnd/jslmport/services/order-service/internal/domain"
	"github.com/siavashbnd/jslmport/shared/go/apperr"
	"github.com/siavashbnd/jslmport/shared/go/auth"
	"github.com/siavashbnd/jslmport/shared/go/httpx"
	"github.com/siavashbnd/jslmport/shared/go/idempotency"
	"github.com/siavashbnd/jslmport/shared/go/money"
)

// Service-token scopes accepted on /internal routes.
const (
	ScopeRead  = "orders:read"
	ScopeWrite = "orders:write"
	ScopeAdmin = "admin"
)

type Handler struct {
	Svc         *app.Service
	Verifier    *auth.Verifier
	Idempotency idempotency.Store
}

func (h *Handler) Routes(r chi.Router) {
	r.Group(func(r chi.Router) {
		r.Use(auth.Middleware(h.Verifier, nil))
		r.With(idempotency.Middleware(h.Idempotency, idempotency.Options{Scope: scopeBySubject("user")})).
			Post("/api/v1/orders", h.create)
		r.Get("/api/v1/orders", h.listMine)
		r.Get("/api/v1/orders/{id}", h.getMine)
		r.Get("/api/v1/orders/{id}/timeline", h.timelineMine)
		r.Post("/api/v1/orders/{id}/cancel", h.cancelMine)
		r.With(idempotency.Middleware(h.Idempotency, idempotency.Options{Scope: scopeBySubject("user")})).
			Post("/api/v1/orders/{id}/pay", h.pay)
	})

	r.Route("/internal/v1/orders", func(r chi.Router) {
		r.Use(auth.Middleware(h.Verifier, nil, auth.TypeService))
		r.With(auth.RequireScope(ScopeRead, ScopeWrite, ScopeAdmin)).Get("/", h.listAll)
		r.With(auth.RequireScope(ScopeRead, ScopeWrite, ScopeAdmin)).Get("/{id}", h.getAny)
		r.With(auth.RequireScope(ScopeRead, ScopeWrite, ScopeAdmin)).Get("/{id}/timeline", h.timelineAny)
		r.With(auth.RequireScope(ScopeWrite, ScopeAdmin)).Post("/{id}/cancel", h.cancelAdmin)
		idem := idempotency.Middleware(h.Idempotency, idempotency.Options{Scope: scopeBySubject("svc")})
		r.With(auth.RequireScope(ScopeAdmin), idem).Post("/{id}/retry", h.retry)
		// Refunds take two different admins: one requests, another approves.
		r.With(auth.RequireScope(ScopeAdmin), idem).Post("/{id}/refund", h.refund)
		r.With(auth.RequireScope(ScopeAdmin), idem).Post("/{id}/refund/approve", h.refundApprove)
		r.With(auth.RequireScope(ScopeAdmin), idem).Post("/{id}/refund/reject", h.refundReject)
		// Releasing a held order also takes two different admins.
		r.With(auth.RequireScope(ScopeAdmin), idem).Post("/{id}/hold/release", h.holdRelease)
		r.With(auth.RequireScope(ScopeAdmin), idem).Post("/{id}/hold/release/approve", h.holdReleaseApprove)
		r.With(auth.RequireScope(ScopeAdmin), idem).Post("/{id}/hold/release/reject", h.holdReleaseReject)
	})
	r.Route("/internal/v1/orders-stats", func(r chi.Router) {
		r.Use(auth.Middleware(h.Verifier, nil, auth.TypeService))
		r.With(auth.RequireScope(ScopeRead, ScopeAdmin)).Get("/", h.stats)
	})
	r.Route("/internal/v1/approvals", func(r chi.Router) {
		r.Use(auth.Middleware(h.Verifier, nil, auth.TypeService))
		r.With(auth.RequireScope(ScopeAdmin)).Get("/", h.listApprovals)
	})

	r.Route("/internal/v1/risk", func(r chi.Router) {
		r.Use(auth.Middleware(h.Verifier, nil, auth.TypeService))
		r.With(auth.RequireScope(ScopeRead, ScopeAdmin)).Get("/blocks", h.listBlocks)
		r.With(auth.RequireScope(ScopeAdmin)).Post("/blocks", h.block)
		r.With(auth.RequireScope(ScopeAdmin)).Post("/blocks/unblock", h.unblock)
		r.With(auth.RequireScope(ScopeRead, ScopeAdmin)).Get("/events", h.riskEvents)
	})
	r.Route("/internal/v1/audit", func(r chi.Router) {
		r.Use(auth.Middleware(h.Verifier, nil, auth.TypeService))
		r.With(auth.RequireScope(ScopeAdmin)).Get("/", h.listAudit)
		r.With(auth.RequireScope(ScopeAdmin)).Get("/verify", h.verifyAudit)
	})
	// Three-way reconciliation: orders against payments and top-ups.
	r.Route("/internal/v1/orders-reconciliation", func(r chi.Router) {
		r.Use(auth.Middleware(h.Verifier, nil, auth.TypeService))
		r.With(auth.RequireScope(ScopeRead, ScopeAdmin)).Get("/runs", h.recoRuns)
		r.With(auth.RequireScope(ScopeRead, ScopeAdmin)).Get("/runs/{run}/mismatches", h.recoMismatches)
		r.With(auth.RequireScope(ScopeAdmin)).Post("/run", h.reconcile)
	})
}

func scopeBySubject(prefix string) func(r *http.Request) string {
	return func(r *http.Request) string {
		return prefix + ":" + auth.ClaimsFrom(r.Context()).Subject + ":" + r.URL.Path
	}
}

// ---- DTOs -------------------------------------------------------------------

type orderDTO struct {
	ID                uuid.UUID              `json:"id"`
	OrderNo           string                 `json:"order_no"`
	UserID            uuid.UUID              `json:"user_id"`
	Status            domain.Status          `json:"status"`
	ProductSnapshot   domain.ProductSnapshot `json:"product_snapshot"`
	PriceSnapshot     domain.PriceSnapshot   `json:"price_snapshot"`
	RecipientMSISDN   string                 `json:"recipient_msisdn"`
	PayAmount         money.Money            `json:"pay_amount"`
	PaymentID         *uuid.UUID             `json:"payment_id"`
	ProviderRequestID *uuid.UUID             `json:"provider_request_id"`
	FailureReason     *string                `json:"failure_reason"`
	CorrelationID     string                 `json:"correlation_id"`
	// UnderReview: held for a person or the top-up's result is not yet
	// definitive. Nothing more happens to the order until it is resolved.
	UnderReview bool       `json:"under_review"`
	Review      *reviewDTO `json:"review,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
}

// reviewDTO is the saga bookkeeping, shown to the admin panel only.
type reviewDTO struct {
	HeldReason       *string    `json:"held_reason"`
	HeldAt           *time.Time `json:"held_at"`
	SupplierReview   *string    `json:"supplier_review"`
	SupplierReviewAt *time.Time `json:"supplier_review_at"`
	DispatchAttempts int        `json:"dispatch_attempts"`
	DispatchError    *string    `json:"dispatch_error"`
	RetryPending     bool       `json:"retry_pending"`
	RetryCount       int        `json:"retry_count"`
}

func utcPtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

func toOrder(o domain.Order) orderDTO {
	return orderDTO{ID: o.ID, OrderNo: o.OrderNo, UserID: o.UserID, Status: o.Status, ProductSnapshot: o.Product,
		PriceSnapshot: o.Price, RecipientMSISDN: o.RecipientMSISDN, PayAmount: o.PayAmount, PaymentID: o.PaymentID,
		ProviderRequestID: o.ProviderRequestID, FailureReason: o.FailureReason, CorrelationID: o.CorrelationID,
		UnderReview: o.HeldReason != nil || o.SupplierReview != nil,
		CreatedAt:   o.CreatedAt.UTC(), UpdatedAt: o.UpdatedAt.UTC()}
}

func toOrderAdmin(o domain.Order) orderDTO {
	d := toOrder(o)
	d.Review = &reviewDTO{HeldReason: o.HeldReason, HeldAt: utcPtr(o.HeldAt), SupplierReview: o.SupplierReview,
		SupplierReviewAt: utcPtr(o.SupplierReviewAt), DispatchAttempts: o.DispatchAttempts, DispatchError: o.DispatchError,
		RetryPending: o.RetryPending, RetryCount: o.RetryCount}
	return d
}

type entryDTO struct {
	FromStatus *domain.Status `json:"from_status"`
	ToStatus   domain.Status  `json:"to_status"`
	Reason     *string        `json:"reason"`
	Actor      domain.Actor   `json:"actor"`
	ActorID    *string        `json:"actor_id"`
	CreatedAt  time.Time      `json:"created_at"`
}

func toTimeline(t app.Timeline) map[string]any {
	entries := make([]entryDTO, 0, len(t.Entries))
	for _, e := range t.Entries {
		entries = append(entries, entryDTO{FromStatus: e.From, ToStatus: e.To, Reason: e.Reason, Actor: e.Actor, ActorID: e.ActorID, CreatedAt: e.CreatedAt.UTC()})
	}
	return map[string]any{
		"order_id": t.Order.ID, "order_no": t.Order.OrderNo, "status": t.Order.Status,
		"correlation_id": t.Order.CorrelationID, "payment_id": t.Order.PaymentID,
		"provider_request_id": t.Order.ProviderRequestID, "entries": entries,
	}
}

// ---- helpers ----------------------------------------------------------------

func userID(r *http.Request) (uuid.UUID, error) {
	id, err := uuid.Parse(auth.ClaimsFrom(r.Context()).Subject)
	if err != nil {
		return uuid.Nil, apperr.Unauthorized("token subject is not a user")
	}
	return id, nil
}

func bearer(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if len(h) > 7 && strings.EqualFold(h[:7], "bearer ") {
		return strings.TrimSpace(h[7:])
	}
	return ""
}

func orderID(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apperr.Write(w, r, apperr.NotFound("order not found"))
		return uuid.Nil, false
	}
	return id, true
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
		return nil, apperr.Validation("invalid cursor", nil)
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

func listQuery(r *http.Request) (app.ListQuery, error) {
	var q app.ListQuery
	v := r.URL.Query()
	bad := map[string]any{}
	if s := v.Get("status"); s != "" {
		st, ok := domain.ParseStatus(s)
		if !ok {
			bad["status"] = "unknown status"
		}
		q.Status = &st
	}
	if s := v.Get("limit"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 || n > app.MaxLimit {
			bad["limit"] = "must be 1..100"
		}
		q.Limit = n
	}
	c, err := decodeCursor(v.Get("cursor"))
	if err != nil {
		bad["cursor"] = "invalid cursor"
	}
	q.After = c
	if len(bad) > 0 {
		return q, apperr.Validation("invalid query", bad)
	}
	return q, nil
}

func (h *Handler) writePage(w http.ResponseWriter, r *http.Request, q app.ListQuery, dto func(domain.Order) orderDTO) {
	items, next, err := h.Svc.List(r.Context(), q)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	out := make([]orderDTO, 0, len(items))
	for _, o := range items {
		out = append(out, dto(o))
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": out, "next_cursor": encodeCursor(next)})
}

// ---- public handlers ------------------------------------------------------------

func (h *Handler) create(w http.ResponseWriter, r *http.Request) {
	uid, err := userID(r)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	var in struct {
		QuoteID         uuid.UUID `json:"quote_id"`
		RecipientMSISDN string    `json:"recipient_msisdn"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		apperr.Write(w, r, err)
		return
	}
	if in.QuoteID == uuid.Nil || in.RecipientMSISDN == "" {
		apperr.Write(w, r, apperr.Validation("invalid order request", map[string]any{"quote_id": "required", "recipient_msisdn": "required"}))
		return
	}
	o, replay, err := h.Svc.Create(r.Context(), app.CreateInput{
		UserID: uid, IdempotencyKey: r.Header.Get(idempotency.Header), QuoteID: in.QuoteID, RecipientMSISDN: in.RecipientMSISDN,
	})
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	if replay {
		w.Header().Set(idempotency.ReplayedHeader, "true")
	}
	w.Header().Set("Location", "/api/v1/orders/"+o.ID.String())
	httpx.WriteJSON(w, http.StatusCreated, toOrder(o))
}

func (h *Handler) listMine(w http.ResponseWriter, r *http.Request) {
	uid, err := userID(r)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	q, err := listQuery(r)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	q.UserID = &uid
	h.writePage(w, r, q, toOrder)
}

func (h *Handler) getMine(w http.ResponseWriter, r *http.Request) {
	uid, err := userID(r)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	id, ok := orderID(w, r)
	if !ok {
		return
	}
	o, err := h.Svc.Get(r.Context(), id, &uid)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, toOrder(o))
}

func (h *Handler) timelineMine(w http.ResponseWriter, r *http.Request) {
	uid, err := userID(r)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	h.timeline(w, r, &uid)
}

func (h *Handler) timeline(w http.ResponseWriter, r *http.Request, owner *uuid.UUID) {
	id, ok := orderID(w, r)
	if !ok {
		return
	}
	t, err := h.Svc.Timeline(r.Context(), id, owner)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, toTimeline(t))
}

func (h *Handler) cancelMine(w http.ResponseWriter, r *http.Request) {
	uid, err := userID(r)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	id, ok := orderID(w, r)
	if !ok {
		return
	}
	o, err := h.Svc.Cancel(r.Context(), id, &uid, domain.ActorUser, uid.String(), "cancelled by user")
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, toOrder(o))
}

func (h *Handler) pay(w http.ResponseWriter, r *http.Request) {
	uid, err := userID(r)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	id, ok := orderID(w, r)
	if !ok {
		return
	}
	var in struct {
		Gateway string `json:"gateway"`
	}
	if r.ContentLength != 0 {
		if err := httpx.DecodeJSON(w, r, &in); err != nil {
			apperr.Write(w, r, err)
			return
		}
	}
	res, err := h.Svc.Pay(r.Context(), id, uid, strings.TrimSpace(in.Gateway))
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"payment_id": res.PaymentID, "redirect_url": res.RedirectURL})
}

// ---- internal (admin) handlers ---------------------------------------------------

func (h *Handler) listAll(w http.ResponseWriter, r *http.Request) {
	q, err := listQuery(r)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	v := r.URL.Query()
	if s := v.Get("user_id"); s != "" {
		u, err := uuid.Parse(s)
		if err != nil {
			apperr.Write(w, r, apperr.Validation("invalid query", map[string]any{"user_id": "must be a uuid"}))
			return
		}
		q.UserID = &u
	}
	q.Stuck = v.Get("stuck") == "true"
	q.Held = v.Get("held") == "true"
	if s := v.Get("order_no"); s != "" {
		exact, suffix, ok := domain.OrderSearch(s)
		if !ok {
			apperr.Write(w, r, apperr.Validation("invalid query", map[string]any{"order_no": "an order number (ORD-YYYYMMDD-NNNNNN) or the short reference from an SMS (123 or #123)"}))
			return
		}
		q.OrderNo, q.OrderNoSuffix = exact, suffix
	}
	h.writePage(w, r, q, toOrderAdmin)
}

func (h *Handler) getAny(w http.ResponseWriter, r *http.Request) {
	id, ok := orderID(w, r)
	if !ok {
		return
	}
	o, err := h.Svc.Get(r.Context(), id, nil)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, toOrderAdmin(o))
}

func (h *Handler) timelineAny(w http.ResponseWriter, r *http.Request) { h.timeline(w, r, nil) }

type adminAction struct {
	AdminID string `json:"admin_id"`
	Reason  string `json:"reason"`
}

func readAdminAction(w http.ResponseWriter, r *http.Request) (adminAction, bool) {
	var in adminAction
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		apperr.Write(w, r, err)
		return in, false
	}
	bad := map[string]any{}
	switch id := strings.TrimSpace(in.AdminID); {
	case id == "":
		bad["admin_id"] = "required"
	case strings.EqualFold(id, "system") || len(id) > 100:
		// "system" is the saga's own actor: no person may pose as it
		// (it would, for example, let one admin approve a refund alone).
		bad["admin_id"] = "reserved or too long"
	}
	if n := len([]rune(strings.TrimSpace(in.Reason))); n < 3 || n > 500 {
		bad["reason"] = "3..500 characters"
	}
	if len(bad) > 0 {
		apperr.Write(w, r, apperr.Validation("invalid admin action", bad))
		return in, false
	}
	return in, true
}

// admin identifies the person (admin_id from the panel), the calling
// service account and the person's IP (X-Admin-IP, set by the panel).
func admin(r *http.Request, a adminAction) app.Admin {
	ip := strings.TrimSpace(r.Header.Get("X-Admin-IP"))
	if ip == "" || len(ip) > 64 {
		ip = httpx.ClientIP(r)
	}
	return app.Admin{ID: strings.TrimSpace(a.AdminID), Via: auth.ClaimsFrom(r.Context()).Subject, ClientIP: ip}
}

func (h *Handler) adminDo(w http.ResponseWriter, r *http.Request, do func(id uuid.UUID, a app.Admin, reason string) (domain.Order, error)) {
	id, ok := orderID(w, r)
	if !ok {
		return
	}
	a, ok := readAdminAction(w, r)
	if !ok {
		return
	}
	o, err := do(id, admin(r, a), strings.TrimSpace(a.Reason))
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, toOrderAdmin(o))
}

func (h *Handler) cancelAdmin(w http.ResponseWriter, r *http.Request) {
	h.adminDo(w, r, func(id uuid.UUID, a app.Admin, reason string) (domain.Order, error) {
		return h.Svc.CancelByAdmin(r.Context(), id, a, reason)
	})
}

func (h *Handler) retry(w http.ResponseWriter, r *http.Request) {
	h.adminDo(w, r, func(id uuid.UUID, a app.Admin, reason string) (domain.Order, error) {
		// The admin panel's own token is passed on: provider-engine checks
		// that the caller may retry, not order-service's account.
		return h.Svc.Retry(r.Context(), id, a, reason, bearer(r))
	})
}

// refund records a refund request (202); nothing moves until approval.
func (h *Handler) refund(w http.ResponseWriter, r *http.Request) {
	id, ok := orderID(w, r)
	if !ok {
		return
	}
	a, ok := readAdminAction(w, r)
	if !ok {
		return
	}
	ra, err := h.Svc.RequestRefund(r.Context(), id, admin(r, a), strings.TrimSpace(a.Reason))
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusAccepted, ra)
}

func (h *Handler) refundDecide(w http.ResponseWriter, r *http.Request, approve bool) {
	id, ok := orderID(w, r)
	if !ok {
		return
	}
	a, ok := readAdminAction(w, r)
	if !ok {
		return
	}
	o, ra, err := h.Svc.DecideRefund(r.Context(), id, admin(r, a), approve, strings.TrimSpace(a.Reason))
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"order": toOrderAdmin(o), "refund_request": ra})
}

// holdRelease records a request to release a held order (202).
func (h *Handler) holdRelease(w http.ResponseWriter, r *http.Request) {
	id, ok := orderID(w, r)
	if !ok {
		return
	}
	a, ok := readAdminAction(w, r)
	if !ok {
		return
	}
	ra, err := h.Svc.RequestHoldRelease(r.Context(), id, admin(r, a), strings.TrimSpace(a.Reason))
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusAccepted, ra)
}

func (h *Handler) holdReleaseDecide(w http.ResponseWriter, r *http.Request, approve bool) {
	id, ok := orderID(w, r)
	if !ok {
		return
	}
	a, ok := readAdminAction(w, r)
	if !ok {
		return
	}
	o, ra, err := h.Svc.DecideHoldRelease(r.Context(), id, admin(r, a), approve, strings.TrimSpace(a.Reason))
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"order": toOrderAdmin(o), "request": ra})
}

func (h *Handler) holdReleaseApprove(w http.ResponseWriter, r *http.Request) {
	h.holdReleaseDecide(w, r, true)
}
func (h *Handler) holdReleaseReject(w http.ResponseWriter, r *http.Request) {
	h.holdReleaseDecide(w, r, false)
}

// stats: orders since ?since= (default: start of today UTC), for the dashboard.
func (h *Handler) stats(w http.ResponseWriter, r *http.Request) {
	now := time.Now().UTC()
	since := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	if v := r.URL.Query().Get("since"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil || t.After(now) || now.Sub(t) > 92*24*time.Hour {
			apperr.Write(w, r, apperr.Validation("invalid since", map[string]any{"since": "RFC 3339 time within the last 92 days"}))
			return
		}
		since = t
	}
	st, err := h.Svc.Repo.Stats(r.Context(), since, now.Add(-h.Svc.StuckAfterDuration()))
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, st)
}

// listApprovals pages two-person requests (refunds and hold releases).
func (h *Handler) listApprovals(w http.ResponseWriter, r *http.Request) {
	v := r.URL.Query()
	q := app.ApprovalQuery{Status: v.Get("status"), Kind: v.Get("kind"), Limit: limitParam(r)}
	bad := map[string]any{}
	if q.Status != "" && q.Status != "pending" && q.Status != "approved" && q.Status != "rejected" {
		bad["status"] = "pending, approved or rejected"
	}
	if q.Kind != "" && q.Kind != app.ApprovalRefund && q.Kind != app.ApprovalReleaseHold {
		bad["kind"] = "refund or release_hold"
	}
	for name, dst := range map[string]**uuid.UUID{"order_id": &q.OrderID, "cursor": &q.Cursor} {
		if s := v.Get(name); s != "" {
			u, err := uuid.Parse(s)
			if err != nil {
				bad[name] = "must be a uuid"
				continue
			}
			*dst = &u
		}
	}
	if len(bad) > 0 {
		apperr.Write(w, r, apperr.Validation("invalid query", bad))
		return
	}
	items, err := h.Svc.ListApprovals(r.Context(), q)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	var next *string
	if len(items) == q.Limit && q.Limit > 0 {
		c := items[len(items)-1].ID.String()
		next = &c
	}
	if items == nil {
		items = []app.RefundApproval{}
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": items, "next_cursor": next})
}

func (h *Handler) refundApprove(w http.ResponseWriter, r *http.Request) { h.refundDecide(w, r, true) }
func (h *Handler) refundReject(w http.ResponseWriter, r *http.Request)  { h.refundDecide(w, r, false) }

// ---- risk ---------------------------------------------------------------------------

type blockInput struct {
	Kind      string     `json:"kind"`
	Value     string     `json:"value"`
	Reason    string     `json:"reason"`
	AdminID   string     `json:"admin_id"`
	ExpiresAt *time.Time `json:"expires_at"`
}

func (h *Handler) setBlock(w http.ResponseWriter, r *http.Request, block bool) {
	var in blockInput
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		apperr.Write(w, r, err)
		return
	}
	bad := map[string]any{}
	switch id := strings.TrimSpace(in.AdminID); {
	case id == "":
		bad["admin_id"] = "required"
	case strings.EqualFold(id, "system") || len(id) > 100:
		// "system" is the saga's own actor: no person may pose as it
		// (it would, for example, let one admin approve a refund alone).
		bad["admin_id"] = "reserved or too long"
	}
	if n := len([]rune(strings.TrimSpace(in.Reason))); n < 3 || n > 500 {
		bad["reason"] = "3..500 characters"
	}
	if len(bad) > 0 {
		apperr.Write(w, r, apperr.Validation("invalid block request", bad))
		return
	}
	e, err := h.Svc.SetBlock(r.Context(), admin(r, adminAction{AdminID: in.AdminID}), in.Kind, strings.TrimSpace(in.Value),
		strings.TrimSpace(in.Reason), block, in.ExpiresAt)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	httpx.WriteJSON(w, map[bool]int{true: http.StatusCreated, false: http.StatusOK}[block], e)
}

func (h *Handler) block(w http.ResponseWriter, r *http.Request)   { h.setBlock(w, r, true) }
func (h *Handler) unblock(w http.ResponseWriter, r *http.Request) { h.setBlock(w, r, false) }

func limitParam(r *http.Request) int {
	n, err := strconv.Atoi(r.URL.Query().Get("limit"))
	if err != nil || n <= 0 || n > app.MaxLimit {
		return 50
	}
	return n
}

func (h *Handler) listBlocks(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	items, err := h.Svc.Repo.ListBlocks(r.Context(), q.Get("kind"), q.Get("value"), limitParam(r))
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	if items == nil {
		items = []app.BlockEntry{}
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": items})
}

type riskEventDTO struct {
	Rule            string         `json:"rule"`
	UserID          *uuid.UUID     `json:"user_id"`
	RecipientMSISDN *string        `json:"recipient_msisdn"`
	OrderID         *uuid.UUID     `json:"order_id"`
	Details         map[string]any `json:"details"`
	CreatedAt       time.Time      `json:"created_at"`
}

func (h *Handler) riskEvents(w http.ResponseWriter, r *http.Request) {
	since := time.Now().Add(-24 * time.Hour)
	if v := r.URL.Query().Get("since"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			apperr.Write(w, r, apperr.Validation("invalid since", map[string]any{"since": "RFC 3339 time"}))
			return
		}
		since = t
	}
	items, err := h.Svc.Repo.ListRiskEvents(r.Context(), since, limitParam(r))
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	out := make([]riskEventDTO, 0, len(items))
	for _, e := range items {
		d := riskEventDTO{Rule: e.Rule, UserID: e.UserID, OrderID: e.OrderID, Details: e.Details, CreatedAt: e.CreatedAt.UTC()}
		if e.RecipientMSISDN != "" {
			m := e.RecipientMSISDN
			d.RecipientMSISDN = &m
		}
		if d.Details == nil {
			d.Details = map[string]any{}
		}
		out = append(out, d)
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": out})
}

// ---- audit --------------------------------------------------------------------------

func (h *Handler) listAudit(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	items, err := h.Svc.Repo.ListAudit(r.Context(), q.Get("target_type"), q.Get("target_id"), limitParam(r))
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	if items == nil {
		items = []app.AuditEntry{}
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (h *Handler) verifyAudit(w http.ResponseWriter, r *http.Request) {
	res, err := h.Svc.VerifyAudit(r.Context())
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, res)
}

// ---- reconciliation -----------------------------------------------------------------

func (h *Handler) recoRuns(w http.ResponseWriter, r *http.Request) {
	items, err := h.Svc.Runs(r.Context(), 50)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	if items == nil {
		items = []app.RecoRun{}
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (h *Handler) recoMismatches(w http.ResponseWriter, r *http.Request) {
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
	if items == nil {
		items = []app.Mismatch{}
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": items})
}

// reconcile runs a manual three-way reconciliation (admin). Read-only
// towards payment-service and provider-engine.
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
	if id := strings.TrimSpace(in.AdminID); id == "" || strings.EqualFold(id, "system") || len(id) > 100 {
		apperr.Write(w, r, apperr.Validation("invalid admin_id", map[string]any{"admin_id": "required, not reserved"}))
		return
	}
	run, err := h.Svc.Reconcile(r.Context(), in.From.UTC(), in.To.UTC(), "manual", strings.TrimSpace(in.AdminID))
	if err != nil && run.ID == 0 {
		apperr.Write(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, run)
}
