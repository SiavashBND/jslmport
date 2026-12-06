// Package http exposes the hello service over REST.
package http

import (
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/siavashbnd/jslmport/services/hello-service/internal/app"
	"github.com/siavashbnd/jslmport/services/hello-service/internal/domain"
	"github.com/siavashbnd/jslmport/shared/go/apperr"
	"github.com/siavashbnd/jslmport/shared/go/httpx"
)

type Handler struct{ Svc *app.Service }

func (h *Handler) Routes(r chi.Router) {
	r.Get("/api/v1/hello", h.hello)
}

func (h *Handler) hello(w http.ResponseWriter, r *http.Request) {
	g, err := h.Svc.Greet(r.Context(), r.URL.Query().Get("name"))
	if errors.Is(err, domain.ErrNameTooLong) {
		apperr.Write(w, r, apperr.Validation(err.Error(), map[string]any{"field": "name"}))
		return
	}
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, g)
}
