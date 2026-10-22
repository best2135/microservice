// Package httpapi is the driving REST adapter for the order service.
package httpapi

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/drew/microservice/internal/order/core/domain"
	"github.com/drew/microservice/internal/order/core/port"
	"github.com/drew/microservice/internal/pkg/auth"
	"github.com/drew/microservice/internal/pkg/httpx"
)

// Handler exposes OrderService over HTTP/JSON.
type Handler struct {
	svc    port.OrderService
	authn  auth.Authenticator
	logger *slog.Logger
}

// New returns a Handler backed by svc; every route requires a token that
// authn accepts.
func New(svc port.OrderService, authn auth.Authenticator, logger *slog.Logger) *Handler {
	return &Handler{svc: svc, authn: authn, logger: logger}
}

// Register mounts the routes on mux.
func (h *Handler) Register(mux *http.ServeMux) {
	authed := auth.Require(h.authn)
	mux.Handle("POST /v1/orders", authed(http.HandlerFunc(h.createOrder)))
	mux.Handle("GET /v1/orders", authed(http.HandlerFunc(h.listOrders)))
	mux.Handle("GET /v1/orders/{id}", authed(http.HandlerFunc(h.getOrder)))
	mux.Handle("POST /v1/orders/{id}/cancel", authed(http.HandlerFunc(h.cancelOrder)))
	// Coupons: the core checks the admin role, so the rule lives in one place.
	mux.Handle("POST /v1/coupons", authed(http.HandlerFunc(h.createCoupon)))
	mux.Handle("GET /v1/coupons", authed(http.HandlerFunc(h.listCoupons)))
}

// actor converts the authenticated principal into the core's notion of a
// caller. Require guarantees the principal is present.
func actor(r *http.Request) domain.Actor {
	p, _ := auth.FromContext(r.Context())
	return domain.Actor{ID: p.Subject, Admin: p.HasRole(auth.RoleAdmin)}
}

// ---- wire format -------------------------------------------------------------

// createOrderRequest has no customer_id: orders are always placed for the
// authenticated caller, so nobody can order on someone else's account. The
// strict decoder rejects the field if a client still sends it.
type createOrderRequest struct {
	Items      []itemRequestJSON `json:"items"`
	CouponCode string            `json:"coupon_code,omitempty"`
}

type itemRequestJSON struct {
	ProductID string `json:"product_id"`
	Quantity  int    `json:"quantity"`
}

type orderResponse struct {
	ID              string          `json:"id"`
	CustomerID      string          `json:"customer_id"`
	Status          string          `json:"status"`
	FailureReason   string          `json:"failure_reason,omitempty"`
	Items           []itemResponse  `json:"items"`
	SubtotalCents   int64           `json:"subtotal_cents"`
	CouponCode      string          `json:"coupon_code,omitempty"`
	DiscountCents   int64           `json:"discount_cents"`
	TotalCents      int64           `json:"total_cents"`
	ShippingAddress addressResponse `json:"shipping_address"`
	CreatedAt       time.Time       `json:"created_at"`
	UpdatedAt       time.Time       `json:"updated_at"`
}

type addressResponse struct {
	Name       string `json:"name"`
	Line1      string `json:"line1"`
	Line2      string `json:"line2,omitempty"`
	City       string `json:"city"`
	PostalCode string `json:"postal_code"`
	Country    string `json:"country"`
}

type itemResponse struct {
	ProductID      string `json:"product_id"`
	Name           string `json:"name"`
	Quantity       int    `json:"quantity"`
	UnitPriceCents int64  `json:"unit_price_cents"`
	SubtotalCents  int64  `json:"subtotal_cents"`
}

// ---- handlers ---------------------------------------------------------------

func (h *Handler) createOrder(w http.ResponseWriter, r *http.Request) {
	var req createOrderRequest
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.WriteProblem(w, http.StatusBadRequest, err.Error())
		return
	}
	in := port.CreateOrderInput{
		CustomerID: actor(r).ID, CouponCode: req.CouponCode, Lines: make([]domain.Line, len(req.Items)),
		// Optional: makes the POST safe to retry (the de facto standard header).
		IdempotencyKey: r.Header.Get("Idempotency-Key"),
	}
	for i, it := range req.Items {
		in.Lines[i] = domain.Line{ProductID: it.ProductID, Quantity: it.Quantity}
	}

	o, err := h.svc.CreateOrder(r.Context(), in)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	// 202, not 201: the order exists, but the saga (stock, payment) is still
	// running. The client follows Location to watch the status change.
	w.Header().Set("Location", "/v1/orders/"+o.ID)
	httpx.WriteJSON(w, http.StatusAccepted, toResponse(o))
}

func (h *Handler) getOrder(w http.ResponseWriter, r *http.Request) {
	o, err := h.svc.GetOrder(r.Context(), actor(r), r.PathValue("id"))
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, toResponse(o))
}

// listOrders returns the caller's orders, newest first: GET /v1/orders?limit=20.
func (h *Handler) listOrders(w http.ResponseWriter, r *http.Request) {
	limit := 0 // the core's maximum
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			httpx.WriteProblem(w, http.StatusBadRequest, "limit must be a positive integer")
			return
		}
		limit = n
	}
	orders, err := h.svc.ListOrders(r.Context(), actor(r), limit)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	out := make([]orderResponse, len(orders))
	for i, o := range orders {
		out[i] = toResponse(o)
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"orders": out})
}

func (h *Handler) cancelOrder(w http.ResponseWriter, r *http.Request) {
	o, err := h.svc.CancelOrder(r.Context(), actor(r), r.PathValue("id"))
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, toResponse(o))
}

// writeError is the single domain-error -> HTTP status mapping.
func (h *Handler) writeError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, domain.ErrInvalidArgument):
		httpx.WriteProblem(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, domain.ErrNotFound):
		httpx.WriteProblem(w, http.StatusNotFound, err.Error())
	case errors.Is(err, domain.ErrProductNotFound):
		httpx.WriteProblem(w, http.StatusUnprocessableEntity, err.Error())
	case errors.Is(err, domain.ErrForbidden):
		httpx.WriteProblem(w, http.StatusForbidden, err.Error())
	case errors.Is(err, domain.ErrCouponInvalid):
		httpx.WriteProblem(w, http.StatusUnprocessableEntity, err.Error())
	case errors.Is(err, domain.ErrCouponExhausted), errors.Is(err, domain.ErrCouponExists):
		httpx.WriteProblem(w, http.StatusConflict, err.Error())
	case errors.Is(err, domain.ErrNoShippingAddress):
		httpx.WriteProblem(w, http.StatusUnprocessableEntity, "add a shipping address first: PUT /v1/customers/me on the customer service")
	case errors.Is(err, domain.ErrInvalidState):
		httpx.WriteProblem(w, http.StatusConflict, err.Error())
	case errors.Is(err, domain.ErrInventoryUnavailable), errors.Is(err, domain.ErrCustomerUnavailable):
		h.logger.ErrorContext(r.Context(), "dependency unavailable", slog.Any("error", err))
		w.Header().Set("Retry-After", "1")
		httpx.WriteProblem(w, http.StatusServiceUnavailable, "a service we depend on is temporarily unavailable, please retry")
	case errors.Is(err, context.Canceled):
		// Client went away; nothing useful to send.
	default:
		h.logger.ErrorContext(r.Context(), "request failed", slog.Any("error", err))
		httpx.WriteProblem(w, http.StatusInternalServerError, "internal server error")
	}
}

func toResponse(o domain.Order) orderResponse {
	items := make([]itemResponse, len(o.Items))
	for i, it := range o.Items {
		items[i] = itemResponse{
			ProductID:      it.ProductID,
			Name:           it.Name,
			Quantity:       it.Quantity,
			UnitPriceCents: it.UnitPriceCents,
			SubtotalCents:  it.SubtotalCents(),
		}
	}
	a := o.ShippingAddress
	return orderResponse{
		ID:            o.ID,
		CustomerID:    o.CustomerID,
		Status:        string(o.Status),
		FailureReason: o.FailureReason,
		Items:         items,
		SubtotalCents: o.SubtotalCents(),
		CouponCode:    o.Discount.CouponCode,
		DiscountCents: o.Discount.Cents,
		TotalCents:    o.TotalCents(),
		ShippingAddress: addressResponse{
			Name: a.Name, Line1: a.Line1, Line2: a.Line2, City: a.City, PostalCode: a.PostalCode, Country: a.Country,
		},
		CreatedAt: o.CreatedAt,
		UpdatedAt: o.UpdatedAt,
	}
}

// ---- coupons ------------------------------------------------------------------

type couponJSON struct {
	Code             string    `json:"code"`
	PercentOff       int       `json:"percent_off,omitempty"`
	AmountOffCents   int64     `json:"amount_off_cents,omitempty"`
	MinSubtotalCents int64     `json:"min_subtotal_cents,omitempty"`
	ExpiresAt        time.Time `json:"expires_at"`
	MaxRedemptions   int       `json:"max_redemptions"`
	Redemptions      int       `json:"redemptions"`
}

func (h *Handler) createCoupon(w http.ResponseWriter, r *http.Request) {
	var req couponJSON
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.WriteProblem(w, http.StatusBadRequest, err.Error())
		return
	}
	c, err := h.svc.CreateCoupon(r.Context(), actor(r), domain.CouponInput{
		Code: req.Code, PercentOff: req.PercentOff, AmountOffCents: req.AmountOffCents,
		MinSubtotalCents: req.MinSubtotalCents, ExpiresAt: req.ExpiresAt, MaxRedemptions: req.MaxRedemptions,
	})
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusCreated, toCouponJSON(c))
}

func (h *Handler) listCoupons(w http.ResponseWriter, r *http.Request) {
	cs, err := h.svc.ListCoupons(r.Context(), actor(r))
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	out := make([]couponJSON, len(cs))
	for i, c := range cs {
		out[i] = toCouponJSON(c)
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"coupons": out})
}

func toCouponJSON(c domain.Coupon) couponJSON {
	return couponJSON{
		Code: c.Code, PercentOff: c.PercentOff, AmountOffCents: c.AmountOffCents, MinSubtotalCents: c.MinSubtotalCents,
		ExpiresAt: c.ExpiresAt, MaxRedemptions: c.MaxRedemptions, Redemptions: c.Redemptions,
	}
}
