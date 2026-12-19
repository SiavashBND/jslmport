// Package http exposes notification-service's read-only internal API
// (contracts/openapi/notification-service.yaml).
package http

import (
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/siavashbnd/jslmport/services/notification-service/internal/adapters/sms"
	"github.com/siavashbnd/jslmport/services/notification-service/internal/app"
	"github.com/siavashbnd/jslmport/services/notification-service/internal/domain"
	"github.com/siavashbnd/jslmport/shared/go/apperr"
	"github.com/siavashbnd/jslmport/shared/go/auth"
	"github.com/siavashbnd/jslmport/shared/go/httpx"
	"github.com/siavashbnd/jslmport/shared/go/money"
)

// Scopes accepted on /internal routes.
const (
	ScopeRead  = "notifications:read"
	ScopeAdmin = "admin"
)

type Handler struct {
	Svc      *app.Service
	Verifier *auth.Verifier
	// DevInbox is the mock SMS provider; nil outside dev.
	DevInbox *sms.Mock
}

func (h *Handler) Routes(r chi.Router) {
	r.Route("/internal/v1", func(r chi.Router) {
		r.Use(auth.Middleware(h.Verifier, nil, auth.TypeService))
		r.With(auth.RequireScope(ScopeRead, ScopeAdmin)).Get("/notifications", h.list)
		if h.DevInbox != nil {
			r.With(auth.RequireScope(ScopeAdmin)).Get("/dev/sms", h.devInbox)
		}
	})
}

type notificationDTO struct {
	ID         uuid.UUID    `json:"id"`
	UserID     *uuid.UUID   `json:"user_id"`
	OrderID    uuid.UUID    `json:"order_id"`
	EventType  string       `json:"event_type"`
	Channel    string       `json:"channel"`
	Template   string       `json:"template"`
	Amount     *money.Money `json:"amount"`
	Status     string       `json:"status"`
	SkipReason *string      `json:"skip_reason"`
	Language   *string      `json:"language"`
	Parts      int          `json:"parts"`
	Attempts   int          `json:"attempts"`
	LastError  *string      `json:"last_error"`
	SendAfter  time.Time    `json:"send_after"`
	SentAt     *time.Time   `json:"sent_at"`
	CreatedAt  time.Time    `json:"created_at"`
	UpdatedAt  time.Time    `json:"updated_at"`
}

func optional(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func toDTO(n domain.Notification) notificationDTO {
	d := notificationDTO{ID: n.ID, UserID: n.UserID, OrderID: n.OrderID, EventType: n.EventType, Channel: n.Channel,
		Template: string(n.Template), Amount: n.Amount, Status: string(n.Status), SkipReason: optional(n.SkipReason),
		Language: optional(n.Language), Parts: n.Parts, Attempts: n.Attempts, LastError: optional(n.LastError),
		SendAfter: n.SendAfter.UTC(), CreatedAt: n.CreatedAt.UTC(), UpdatedAt: n.UpdatedAt.UTC()}
	if n.SentAt != nil {
		t := n.SentAt.UTC()
		d.SentAt = &t
	}
	return d
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f := app.ListFilter{Cursor: q.Get("cursor")}
	for name, dst := range map[string]**uuid.UUID{"user_id": &f.UserID, "order_id": &f.OrderID} {
		if v := q.Get(name); v != "" {
			id, err := uuid.Parse(v)
			if err != nil {
				apperr.Write(w, r, apperr.Validation("invalid "+name, map[string]any{"field": name}))
				return
			}
			*dst = &id
		}
	}
	if f.UserID == nil && f.OrderID == nil {
		apperr.Write(w, r, apperr.Validation("user_id or order_id is required", map[string]any{"field": "order_id"}))
		return
	}
	if f.Cursor != "" {
		if _, err := uuid.Parse(f.Cursor); err != nil {
			apperr.Write(w, r, apperr.Validation("invalid cursor", map[string]any{"field": "cursor"}))
			return
		}
	}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 100 {
			apperr.Write(w, r, apperr.Validation("limit must be 1..100", map[string]any{"field": "limit"}))
			return
		}
		f.Limit = n
	}
	items, next, err := h.Svc.List(r.Context(), f)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	out := make([]notificationDTO, 0, len(items))
	for _, n := range items {
		out = append(out, toDTO(n))
	}
	var nc *string
	if next != "" {
		nc = &next
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": out, "next_cursor": nc})
}

// devInbox: what the mock SMS provider "delivered" to a number (dev only).
func (h *Handler) devInbox(w http.ResponseWriter, r *http.Request) {
	to := r.URL.Query().Get("phone")
	if to == "" {
		apperr.Write(w, r, apperr.Validation("phone is required", map[string]any{"field": "phone"}))
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": h.DevInbox.Inbox(to)})
}
