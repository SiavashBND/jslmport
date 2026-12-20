// Package http exposes identity-service over REST (contracts/openapi/identity-service.yaml).
package http

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/siavashbnd/jslmport/services/identity-service/internal/adapters/sms"
	"github.com/siavashbnd/jslmport/services/identity-service/internal/adapters/svcclients"
	"github.com/siavashbnd/jslmport/services/identity-service/internal/app"
	"github.com/siavashbnd/jslmport/services/identity-service/internal/domain"
	"github.com/siavashbnd/jslmport/shared/go/apperr"
	"github.com/siavashbnd/jslmport/shared/go/auth"
	"github.com/siavashbnd/jslmport/shared/go/httpx"
)

// ScopeAdmin is the admin panel's scope: read-only user views.
const ScopeAdmin = "admin"

// ScopeContact lets a service read a user's phone number (notification-service).
const ScopeContact = "users:contact"

type Handler struct {
	Auth     *app.AuthService
	Users    *app.UserService
	Verifier *auth.Verifier
	JWKS     func() auth.JWKSet
	// DevSMS exposes the mock SMS inbox (dev only; nil otherwise).
	DevSMS *sms.Mock

	// Service accounts (client credentials). Nil disables the endpoint.
	ServiceClients  *svcclients.Registry
	ServiceTokens   ServiceTokenIssuer
	ServiceTokenTTL time.Duration
}

type ServiceTokenIssuer interface {
	IssueService(subject string, scopes []string, ttl time.Duration) (string, error)
}

func (h *Handler) Routes(r chi.Router) {
	r.Post("/api/v1/auth/otp/request", h.requestOTP)
	r.Post("/api/v1/auth/otp/verify", h.verifyOTP)
	r.Post("/api/v1/auth/refresh", h.refresh)
	r.Get("/.well-known/jwks.json", h.jwks)

	r.Group(func(r chi.Router) {
		r.Use(auth.Middleware(h.Verifier, func(ctx context.Context, c *auth.Claims) (bool, error) {
			return h.Auth.Revoked.IsRevoked(ctx, c.SessionID)
		}))
		r.Post("/api/v1/auth/logout", h.logout)
		r.Get("/api/v1/users/me", h.me)
		r.Get("/api/v1/users/me/permissions", h.permissions)
		r.Get("/api/v1/profiles/me", h.getProfile)
		r.Put("/api/v1/profiles/me", h.putProfile)
		r.Get("/api/v1/profiles/me/addresses", h.listAddresses)
		r.Post("/api/v1/profiles/me/addresses", h.createAddress)
	})

	if h.ServiceClients != nil {
		r.Post("/internal/v1/auth/token", h.serviceToken)
	}
	r.Route("/internal/v1/users", func(r chi.Router) {
		r.Use(auth.Middleware(h.Verifier, nil, auth.TypeService))
		// A user's phone number and language, for notification-service only.
		r.With(auth.RequireScope(ScopeContact)).Get("/{id}/contact", h.contact)
		// Read-only view for the admin panel (it masks phones per role).
		r.With(auth.RequireScope(ScopeAdmin)).Get("/", h.adminListUsers)
		r.With(auth.RequireScope(ScopeAdmin)).Get("/{id}", h.adminGetUser)
	})
	if h.DevSMS != nil {
		r.Get("/internal/v1/dev/sms/last", h.devLastSMS)
	}
}

// ---- DTOs -------------------------------------------------------------------

type userDTO struct {
	ID          uuid.UUID `json:"id"`
	Phone       string    `json:"phone"`
	Status      string    `json:"status"`
	CountryCode string    `json:"country_code"`
	CreatedAt   time.Time `json:"created_at"`
}

func toUser(u domain.User) userDTO {
	return userDTO{ID: u.ID, Phone: u.Phone, Status: u.Status, CountryCode: u.CountryCode, CreatedAt: u.CreatedAt.UTC()}
}

type tokenPairDTO struct {
	AccessToken  string  `json:"access_token"`
	RefreshToken string  `json:"refresh_token"`
	TokenType    string  `json:"token_type"`
	ExpiresIn    int     `json:"expires_in"`
	User         userDTO `json:"user"`
	IsNewUser    bool    `json:"is_new_user"`
}

func toTokenPair(r app.LoginResult) tokenPairDTO {
	return tokenPairDTO{
		AccessToken: r.Access.Token, RefreshToken: r.RefreshToken, TokenType: "Bearer",
		ExpiresIn: int(r.Access.ExpiresIn.Seconds()), User: toUser(r.User), IsNewUser: r.IsNewUser,
	}
}

type profileDTO struct {
	UserID            uuid.UUID                `json:"user_id"`
	FullName          string                   `json:"full_name"`
	Language          string                   `json:"language"`
	NotificationPrefs domain.NotificationPrefs `json:"notification_prefs"`
}

type addressDTO struct {
	ID          uuid.UUID `json:"id"`
	Label       string    `json:"label"`
	CountryCode string    `json:"country_code"`
	Province    string    `json:"province"`
	City        string    `json:"city"`
	Line1       string    `json:"line1"`
	PostalCode  string    `json:"postal_code"`
	CreatedAt   time.Time `json:"created_at"`
}

func toAddress(a domain.Address) addressDTO {
	return addressDTO{ID: a.ID, Label: a.Label, CountryCode: a.CountryCode, Province: a.Province, City: a.City,
		Line1: a.Line1, PostalCode: a.PostalCode, CreatedAt: a.CreatedAt.UTC()}
}

// ---- handlers ---------------------------------------------------------------

func (h *Handler) requestOTP(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Phone    string `json:"phone"`
		DeviceID string `json:"device_id"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		apperr.Write(w, r, err)
		return
	}
	sent, err := h.Auth.RequestOTP(r.Context(), in.Phone, httpx.ClientIP(r), in.DeviceID)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusAccepted, map[string]int{
		"expires_in": int(sent.ExpiresIn.Seconds()), "resend_after": int(sent.ResendAfter.Seconds()),
	})
}

func (h *Handler) verifyOTP(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Phone  string `json:"phone"`
		Code   string `json:"code"`
		Device struct {
			DeviceID string `json:"device_id"`
			Name     string `json:"name"`
			Platform string `json:"platform"`
		} `json:"device"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		apperr.Write(w, r, err)
		return
	}
	res, err := h.Auth.VerifyOTP(r.Context(), app.VerifyInput{
		Phone: in.Phone, Code: in.Code, ClientIP: httpx.ClientIP(r),
		Device: domain.DeviceInput{DeviceID: in.Device.DeviceID, Name: in.Device.Name, Platform: in.Device.Platform},
	})
	if err != nil {
		writeErr(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	httpx.WriteJSON(w, http.StatusOK, toTokenPair(res))
}

func (h *Handler) refresh(w http.ResponseWriter, r *http.Request) {
	var in struct {
		RefreshToken string `json:"refresh_token"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		apperr.Write(w, r, err)
		return
	}
	res, err := h.Auth.Refresh(r.Context(), in.RefreshToken)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	httpx.WriteJSON(w, http.StatusOK, toTokenPair(res))
}

func (h *Handler) logout(w http.ResponseWriter, r *http.Request) {
	if err := h.Auth.Logout(r.Context(), auth.ClaimsFrom(r.Context()).SessionID); err != nil {
		apperr.Write(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) jwks(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Cache-Control", "public, max-age=300")
	httpx.WriteJSON(w, http.StatusOK, h.JWKS())
}

func userID(r *http.Request) (uuid.UUID, error) {
	id, err := uuid.Parse(auth.ClaimsFrom(r.Context()).UserID())
	if err != nil {
		return uuid.Nil, apperr.Unauthorized("invalid subject")
	}
	return id, nil
}

func (h *Handler) me(w http.ResponseWriter, r *http.Request) {
	id, err := userID(r)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	u, err := h.Users.Me(r.Context(), id)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, toUser(u))
}

func (h *Handler) permissions(w http.ResponseWriter, r *http.Request) {
	id, err := userID(r)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	roles, perms, err := h.Users.Permissions(r.Context(), id)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string][]string{"roles": roles, "permissions": perms})
}

func (h *Handler) getProfile(w http.ResponseWriter, r *http.Request) {
	id, err := userID(r)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	p, err := h.Users.Profile(r.Context(), id)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, profileDTO(p))
}

func (h *Handler) putProfile(w http.ResponseWriter, r *http.Request) {
	id, err := userID(r)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	var in struct {
		FullName          string                    `json:"full_name"`
		Language          string                    `json:"language"`
		NotificationPrefs *domain.NotificationPrefs `json:"notification_prefs"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		apperr.Write(w, r, err)
		return
	}
	p := domain.Profile{UserID: id, FullName: in.FullName, Language: in.Language, NotificationPrefs: domain.NotificationPrefs{SMS: true, Push: true}}
	if in.NotificationPrefs != nil {
		p.NotificationPrefs = *in.NotificationPrefs
	}
	p, err = h.Users.UpdateProfile(r.Context(), p)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, profileDTO(p))
}

func (h *Handler) listAddresses(w http.ResponseWriter, r *http.Request) {
	id, err := userID(r)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	list, err := h.Users.Addresses(r.Context(), id)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	items := make([]addressDTO, 0, len(list))
	for _, a := range list {
		items = append(items, toAddress(a))
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (h *Handler) createAddress(w http.ResponseWriter, r *http.Request) {
	id, err := userID(r)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	var in struct {
		Label       string `json:"label"`
		CountryCode string `json:"country_code"`
		Province    string `json:"province"`
		City        string `json:"city"`
		Line1       string `json:"line1"`
		PostalCode  string `json:"postal_code"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		apperr.Write(w, r, err)
		return
	}
	a, err := h.Users.AddAddress(r.Context(), domain.Address{UserID: id, Label: in.Label, CountryCode: in.CountryCode,
		Province: in.Province, City: in.City, Line1: in.Line1, PostalCode: in.PostalCode})
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusCreated, toAddress(a))
}

// devLastSMS returns the last mock SMS to a phone (dev only, internal network).
func (h *Handler) devLastSMS(w http.ResponseWriter, r *http.Request) {
	p, err := domain.NormalizePhone(r.URL.Query().Get("phone"), []string{"IR", "AF"})
	if err != nil {
		apperr.Write(w, r, apperr.Validation("invalid phone", nil))
		return
	}
	msg, err := h.DevSMS.Last(r.Context(), p.E164)
	if err != nil {
		apperr.Write(w, r, apperr.Internal(err))
		return
	}
	if msg == nil {
		apperr.Write(w, r, apperr.NotFound("no message"))
		return
	}
	httpx.WriteJSON(w, http.StatusOK, msg)
}

func (h *Handler) contact(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apperr.Write(w, r, apperr.NotFound("user not found"))
		return
	}
	c, err := h.Users.Contact(r.Context(), id)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	httpx.WriteJSON(w, http.StatusOK, c)
}

func (h *Handler) adminGetUser(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apperr.Write(w, r, apperr.NotFound("user not found"))
		return
	}
	u, err := h.Users.AdminGet(r.Context(), id)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	httpx.WriteJSON(w, http.StatusOK, u)
}

// adminListUsers pages users newest first (cursor: created_at|id), or finds
// one by phone (any accepted format, normalized like at login).
func (h *Handler) adminListUsers(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit := 50
	if s := q.Get("limit"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 || n > 100 {
			apperr.Write(w, r, apperr.Validation("invalid query", map[string]any{"limit": "1..100"}))
			return
		}
		limit = n
	}
	var phone string
	if s := q.Get("phone"); s != "" {
		p, err := domain.NormalizePhone(s, []string{"IR", "AF"})
		if err != nil {
			apperr.Write(w, r, apperr.Validation("invalid query", map[string]any{"phone": "a phone number"}))
			return
		}
		phone = p.E164
	}
	var after *app.UserCursor
	if s := q.Get("cursor"); s != "" {
		at, id, ok := strings.Cut(s, "|")
		t, err1 := time.Parse(time.RFC3339Nano, at)
		u, err2 := uuid.Parse(id)
		if !ok || err1 != nil || err2 != nil {
			apperr.Write(w, r, apperr.Validation("invalid query", map[string]any{"cursor": "as returned in next_cursor"}))
			return
		}
		after = &app.UserCursor{CreatedAt: t, ID: u}
	}
	items, err := h.Users.AdminList(r.Context(), phone, after, limit)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	var next *string
	if phone == "" && len(items) == limit {
		last := items[len(items)-1]
		c := last.CreatedAt.Format(time.RFC3339Nano) + "|" + last.ID.String()
		next = &c
	}
	w.Header().Set("Cache-Control", "no-store")
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": items, "next_cursor": next})
}

// writeErr adds Retry-After for rate-limit errors.
func writeErr(w http.ResponseWriter, r *http.Request, err error) {
	if e := apperr.From(err); e.Status == http.StatusTooManyRequests {
		if s, ok := e.Details["retry_after"].(int); ok {
			w.Header().Set("Retry-After", itoa(s))
		}
	}
	apperr.Write(w, r, err)
}

func itoa(i int) string {
	if i <= 0 {
		return "1"
	}
	b := []byte{}
	for ; i > 0; i /= 10 {
		b = append([]byte{byte('0' + i%10)}, b...)
	}
	return string(b)
}

// serviceToken implements client credentials for service accounts: other
// services exchange their id and secret for a short-lived service token.
// Reachable only on the internal network (the gateway does not route /internal).
func (h *Handler) serviceToken(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ClientID     string   `json:"client_id"`
		ClientSecret string   `json:"client_secret"`
		Scope        []string `json:"scope"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		apperr.Write(w, r, err)
		return
	}
	scopes, ok := h.ServiceClients.Authenticate(in.ClientID, in.ClientSecret, in.Scope)
	if !ok {
		apperr.Write(w, r, apperr.Unauthorized("invalid client credentials"))
		return
	}
	ttl := h.ServiceTokenTTL
	if ttl <= 0 {
		ttl = 10 * time.Minute
	}
	t, err := h.ServiceTokens.IssueService(in.ClientID, scopes, ttl)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"access_token": t, "token_type": "Bearer", "expires_in": int(ttl.Seconds()), "scope": scopes,
	})
}
