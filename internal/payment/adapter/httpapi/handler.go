// Package httpapi lets customers see the payment for their order.
package httpapi

import (
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/drew/microservice/internal/payment/core/domain"
	"github.com/drew/microservice/internal/payment/core/port"
	"github.com/drew/microservice/internal/pkg/auth"
	"github.com/drew/microservice/internal/pkg/httpx"
)

// Handler serves GET /v1/payments?order_id=.
type Handler struct {
	svc    port.PaymentService
	authn  auth.Authenticator
	logger *slog.Logger
}

// New returns a Handler backed by svc.
func New(svc port.PaymentService, authn auth.Authenticator, logger *slog.Logger) *Handler {
	return &Handler{svc: svc, authn: authn, logger: logger}
}

// Register mounts the routes on mux.
func (h *Handler) Register(mux *http.ServeMux) {
	mux.Handle("GET /v1/payments", auth.Require(h.authn)(http.HandlerFunc(h.get)))
}

type paymentJSON struct {
	OrderID       string    `json:"order_id"`
	Status        string    `json:"status"`
	AmountCents   int64     `json:"amount_cents"`
	ProviderRef   string    `json:"provider_ref,omitempty"`
	FailureReason string    `json:"failure_reason,omitempty"`
	UpdatedAt     time.Time `json:"updated_at"`
}

func (h *Handler) get(w http.ResponseWriter, r *http.Request) {
	orderID := r.URL.Query().Get("order_id")
	if orderID == "" {
		httpx.WriteProblem(w, http.StatusBadRequest, "order_id is required")
		return
	}
	pr, _ := auth.FromContext(r.Context())
	p, err := h.svc.Get(r.Context(), domain.Actor{ID: pr.Subject, Admin: pr.HasRole(auth.RoleAdmin)}, orderID)
	switch {
	case errors.Is(err, domain.ErrNotFound):
		httpx.WriteProblem(w, http.StatusNotFound, "no payment for this order")
		return
	case err != nil:
		h.logger.ErrorContext(r.Context(), "request failed", slog.Any("error", err))
		httpx.WriteProblem(w, http.StatusInternalServerError, "internal server error")
		return
	}
	httpx.WriteJSON(w, http.StatusOK, paymentJSON{
		OrderID: p.OrderID, Status: string(p.Status), AmountCents: p.AmountCents,
		ProviderRef: p.ProviderRef, FailureReason: p.FailureReason, UpdatedAt: p.UpdatedAt,
	})
}
