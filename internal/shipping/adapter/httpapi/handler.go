// Package httpapi lets customers track their parcel.
package httpapi

import (
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/drew/microservice/internal/pkg/auth"
	"github.com/drew/microservice/internal/pkg/httpx"
	"github.com/drew/microservice/internal/shipping/core/domain"
	"github.com/drew/microservice/internal/shipping/core/port"
)

// Handler serves GET /v1/shipments?order_id=.
type Handler struct {
	svc    port.ShippingService
	authn  auth.Authenticator
	logger *slog.Logger
}

// New returns a Handler backed by svc.
func New(svc port.ShippingService, authn auth.Authenticator, logger *slog.Logger) *Handler {
	return &Handler{svc: svc, authn: authn, logger: logger}
}

// Register mounts the routes on mux.
func (h *Handler) Register(mux *http.ServeMux) {
	mux.Handle("GET /v1/shipments", auth.Require(h.authn)(http.HandlerFunc(h.get)))
}

type shipmentJSON struct {
	OrderID        string     `json:"order_id"`
	Status         string     `json:"status"`
	Carrier        string     `json:"carrier,omitempty"`
	TrackingNumber string     `json:"tracking_number,omitempty"`
	NextStepAt     *time.Time `json:"next_step_at,omitempty"`
	UpdatedAt      time.Time  `json:"updated_at"`
}

func (h *Handler) get(w http.ResponseWriter, r *http.Request) {
	orderID := r.URL.Query().Get("order_id")
	if orderID == "" {
		httpx.WriteProblem(w, http.StatusBadRequest, "order_id is required")
		return
	}
	pr, _ := auth.FromContext(r.Context())
	s, err := h.svc.Get(r.Context(), domain.Actor{ID: pr.Subject, Admin: pr.HasRole(auth.RoleAdmin)}, orderID)
	switch {
	case errors.Is(err, domain.ErrNotFound):
		httpx.WriteProblem(w, http.StatusNotFound, "no shipment for this order")
		return
	case err != nil:
		h.logger.ErrorContext(r.Context(), "request failed", slog.Any("error", err))
		httpx.WriteProblem(w, http.StatusInternalServerError, "internal server error")
		return
	}
	out := shipmentJSON{OrderID: s.OrderID, Status: string(s.Status), Carrier: s.Carrier, TrackingNumber: s.TrackingNumber, UpdatedAt: s.UpdatedAt}
	if !s.NextStepAt.IsZero() {
		out.NextStepAt = &s.NextStepAt
	}
	httpx.WriteJSON(w, http.StatusOK, out)
}
