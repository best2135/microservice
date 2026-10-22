// Package httpapi exposes a customer's notifications over REST, so you can
// see what the background workers did.
package httpapi

import (
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/drew/microservice/internal/notification/core/domain"
	"github.com/drew/microservice/internal/notification/core/port"
	"github.com/drew/microservice/internal/pkg/auth"
	"github.com/drew/microservice/internal/pkg/httpx"
)

// Handler serves GET /v1/notifications.
type Handler struct {
	svc    port.NotificationService
	authn  auth.Authenticator
	logger *slog.Logger
}

// New returns a Handler backed by svc.
func New(svc port.NotificationService, authn auth.Authenticator, logger *slog.Logger) *Handler {
	return &Handler{svc: svc, authn: authn, logger: logger}
}

// Register mounts the routes on mux.
func (h *Handler) Register(mux *http.ServeMux) {
	mux.Handle("GET /v1/notifications", auth.Require(h.authn)(http.HandlerFunc(h.list)))
	mux.Handle("GET /v1/notifications/admin", auth.Require(h.authn, auth.RoleAdmin)(http.HandlerFunc(h.listAdmin)))
}

type notificationDTO struct {
	ID        string    `json:"id"`
	OrderID   string    `json:"order_id"`
	Kind      string    `json:"kind"`
	Message   string    `json:"message"`
	CreatedAt time.Time `json:"created_at"`
}

func actor(r *http.Request) domain.Actor {
	p, _ := auth.FromContext(r.Context())
	return domain.Actor{ID: p.Subject, Admin: p.HasRole(auth.RoleAdmin)}
}

// list returns the caller's notifications; admins may pass ?customer_id=.
func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	items, err := h.svc.ListNotifications(r.Context(), actor(r), r.URL.Query().Get("customer_id"))
	h.respond(w, r, items, err)
}

// listAdmin returns alerts for the admins (low stock).
func (h *Handler) listAdmin(w http.ResponseWriter, r *http.Request) {
	items, err := h.svc.ListAdminAlerts(r.Context(), actor(r))
	h.respond(w, r, items, err)
}

func (h *Handler) respond(w http.ResponseWriter, r *http.Request, items []domain.Notification, err error) {
	switch {
	case errors.Is(err, domain.ErrForbidden):
		httpx.WriteProblem(w, http.StatusForbidden, err.Error())
		return
	case err != nil:
		h.logger.ErrorContext(r.Context(), "request failed", slog.Any("error", err))
		httpx.WriteProblem(w, http.StatusInternalServerError, "internal server error")
		return
	}
	out := make([]notificationDTO, len(items))
	for i, n := range items {
		out[i] = notificationDTO{ID: n.ID, OrderID: n.OrderID, Kind: string(n.Kind), Message: n.Message, CreatedAt: n.CreatedAt}
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"notifications": out})
}
