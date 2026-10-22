// Package httpapi is the cart REST adapter. Every route acts on the caller's
// own cart.
package httpapi

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/drew/microservice/internal/cart/core/domain"
	"github.com/drew/microservice/internal/cart/core/port"
	"github.com/drew/microservice/internal/pkg/auth"
	"github.com/drew/microservice/internal/pkg/httpx"
)

// Handler exposes CartService over HTTP/JSON.
type Handler struct {
	svc    port.CartService
	authn  auth.Authenticator
	logger *slog.Logger
	// OrdersURL prefixes the Location of a checked-out order.
	ordersURL string
}

// New returns a Handler backed by svc. ordersURL is the order service's base
// URL as clients see it ("" for a path-only Location).
func New(svc port.CartService, authn auth.Authenticator, logger *slog.Logger, ordersURL string) *Handler {
	return &Handler{svc: svc, authn: authn, logger: logger, ordersURL: ordersURL}
}

// Register mounts the routes on mux.
func (h *Handler) Register(mux *http.ServeMux) {
	authed := auth.Require(h.authn)
	mux.Handle("GET /v1/cart", authed(http.HandlerFunc(h.get)))
	mux.Handle("PUT /v1/cart/items/{product_id}", authed(http.HandlerFunc(h.setItem)))
	mux.Handle("PUT /v1/cart/coupon", authed(http.HandlerFunc(h.setCoupon)))
	mux.Handle("DELETE /v1/cart", authed(http.HandlerFunc(h.clear)))
	mux.Handle("POST /v1/cart/checkout", authed(http.HandlerFunc(h.checkout)))
}

type lineJSON struct {
	ProductID      string `json:"product_id"`
	Name           string `json:"name"`
	Quantity       int    `json:"quantity"`
	UnitPriceCents int64  `json:"unit_price_cents"`
	SubtotalCents  int64  `json:"subtotal_cents"`
}

type cartJSON struct {
	Items         []lineJSON `json:"items"`
	CouponCode    string     `json:"coupon_code,omitempty"`
	SubtotalCents int64      `json:"subtotal_cents"`
	UpdatedAt     time.Time  `json:"updated_at"`
}

func customer(r *http.Request) string {
	p, _ := auth.FromContext(r.Context())
	return p.Subject
}

func (h *Handler) get(w http.ResponseWriter, r *http.Request) {
	c, err := h.svc.Get(r.Context(), customer(r))
	h.respond(w, r, c, err)
}

func (h *Handler) setItem(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Quantity int `json:"quantity"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.WriteProblem(w, http.StatusBadRequest, err.Error())
		return
	}
	c, err := h.svc.SetItem(r.Context(), customer(r), r.PathValue("product_id"), req.Quantity)
	h.respond(w, r, c, err)
}

func (h *Handler) setCoupon(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Code string `json:"code"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.WriteProblem(w, http.StatusBadRequest, err.Error())
		return
	}
	c, err := h.svc.SetCoupon(r.Context(), customer(r), req.Code)
	h.respond(w, r, c, err)
}

func (h *Handler) clear(w http.ResponseWriter, r *http.Request) {
	if err := h.svc.Clear(r.Context(), customer(r)); err != nil {
		h.writeError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// checkout answers 202 like the order service: the order exists, the saga
// is running; Location points at the order.
func (h *Handler) checkout(w http.ResponseWriter, r *http.Request) {
	ref, err := h.svc.Checkout(r.Context(), customer(r))
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	w.Header().Set("Location", h.ordersURL+"/v1/orders/"+ref.OrderID)
	httpx.WriteJSON(w, http.StatusAccepted, map[string]any{
		"order_id": ref.OrderID, "status": ref.Status, "total_cents": ref.TotalCents,
	})
}

func (h *Handler) respond(w http.ResponseWriter, r *http.Request, c domain.PricedCart, err error) {
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	out := cartJSON{Items: make([]lineJSON, len(c.Lines)), CouponCode: c.CouponCode, SubtotalCents: c.SubtotalCents, UpdatedAt: c.UpdatedAt}
	for i, l := range c.Lines {
		out.Items[i] = lineJSON{l.ProductID, l.Name, l.Quantity, l.UnitPriceCents, l.SubtotalCents}
	}
	httpx.WriteJSON(w, http.StatusOK, out)
}

func (h *Handler) writeError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, domain.ErrInvalidArgument), errors.Is(err, domain.ErrEmptyCart):
		httpx.WriteProblem(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, domain.ErrProductNotFound), errors.Is(err, domain.ErrCheckoutRejected):
		httpx.WriteProblem(w, http.StatusUnprocessableEntity, err.Error())
	case errors.Is(err, domain.ErrCouponExhausted), errors.Is(err, domain.ErrConflict):
		httpx.WriteProblem(w, http.StatusConflict, err.Error())
	case errors.Is(err, domain.ErrUnavailable):
		w.Header().Set("Retry-After", "1")
		httpx.WriteProblem(w, http.StatusServiceUnavailable, "a service we depend on is temporarily unavailable, please retry")
	case errors.Is(err, context.Canceled):
	default:
		h.logger.ErrorContext(r.Context(), "request failed", slog.Any("error", err))
		httpx.WriteProblem(w, http.StatusInternalServerError, "internal server error")
	}
}
