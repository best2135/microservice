// Package httpapi is the customer REST adapter: customers manage their own
// profile; admins may read anyone's.
package httpapi

import (
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/drew/microservice/internal/customer/core/domain"
	"github.com/drew/microservice/internal/customer/core/port"
	"github.com/drew/microservice/internal/pkg/auth"
	"github.com/drew/microservice/internal/pkg/httpx"
)

// Handler exposes CustomerService over HTTP/JSON.
type Handler struct {
	svc    port.CustomerService
	authn  auth.Authenticator
	logger *slog.Logger
}

// New returns a Handler backed by svc.
func New(svc port.CustomerService, authn auth.Authenticator, logger *slog.Logger) *Handler {
	return &Handler{svc: svc, authn: authn, logger: logger}
}

// Register mounts the routes on mux. Every route needs a token.
func (h *Handler) Register(mux *http.ServeMux) {
	authed := auth.Require(h.authn)
	mux.Handle("GET /v1/customers/me", authed(http.HandlerFunc(h.getMe)))
	mux.Handle("PUT /v1/customers/me", authed(http.HandlerFunc(h.putMe)))
	mux.Handle("GET /v1/customers/{id}", authed(http.HandlerFunc(h.get)))
}

type addressDTO struct {
	Name       string `json:"name"`
	Line1      string `json:"line1"`
	Line2      string `json:"line2,omitempty"`
	City       string `json:"city"`
	PostalCode string `json:"postal_code"`
	Country    string `json:"country"`
}

type profileRequest struct {
	Name            string      `json:"name"`
	Email           string      `json:"email"`
	ShippingAddress *addressDTO `json:"shipping_address"`
}

type customerResponse struct {
	ID              string      `json:"id"`
	Name            string      `json:"name"`
	Email           string      `json:"email"`
	ShippingAddress *addressDTO `json:"shipping_address"`
	CreatedAt       time.Time   `json:"created_at"`
	UpdatedAt       time.Time   `json:"updated_at"`
}

func actor(r *http.Request) domain.Actor {
	p, _ := auth.FromContext(r.Context())
	return domain.Actor{ID: p.Subject, Admin: p.HasRole(auth.RoleAdmin)}
}

func (h *Handler) getMe(w http.ResponseWriter, r *http.Request) {
	a := actor(r)
	c, err := h.svc.Get(r.Context(), a, a.ID)
	if errors.Is(err, domain.ErrNotFound) {
		httpx.WriteProblem(w, http.StatusNotFound, "no profile yet: PUT /v1/customers/me to create one")
		return
	}
	h.respond(w, r, http.StatusOK, c, err)
}

func (h *Handler) putMe(w http.ResponseWriter, r *http.Request) {
	var req profileRequest
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.WriteProblem(w, http.StatusBadRequest, err.Error())
		return
	}
	p := domain.Profile{Name: req.Name, Email: req.Email}
	if a := req.ShippingAddress; a != nil {
		p.ShippingAddress = &domain.Address{
			Name: a.Name, Line1: a.Line1, Line2: a.Line2, City: a.City, PostalCode: a.PostalCode, Country: a.Country,
		}
	}
	c, err := h.svc.UpdateProfile(r.Context(), actor(r), p)
	h.respond(w, r, http.StatusOK, c, err)
}

func (h *Handler) get(w http.ResponseWriter, r *http.Request) {
	c, err := h.svc.Get(r.Context(), actor(r), r.PathValue("id"))
	h.respond(w, r, http.StatusOK, c, err)
}

func (h *Handler) respond(w http.ResponseWriter, r *http.Request, status int, c domain.Customer, err error) {
	switch {
	case err == nil:
		httpx.WriteJSON(w, status, toResponse(c))
	case errors.Is(err, domain.ErrInvalidArgument):
		httpx.WriteProblem(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, domain.ErrForbidden):
		httpx.WriteProblem(w, http.StatusForbidden, err.Error())
	case errors.Is(err, domain.ErrNotFound):
		httpx.WriteProblem(w, http.StatusNotFound, err.Error())
	default:
		h.logger.ErrorContext(r.Context(), "request failed", slog.Any("error", err))
		httpx.WriteProblem(w, http.StatusInternalServerError, "internal server error")
	}
}

func toResponse(c domain.Customer) customerResponse {
	out := customerResponse{ID: c.ID, Name: c.Name, Email: c.Email, CreatedAt: c.CreatedAt, UpdatedAt: c.UpdatedAt}
	if a := c.ShippingAddress; a != nil {
		out.ShippingAddress = &addressDTO{Name: a.Name, Line1: a.Line1, Line2: a.Line2, City: a.City, PostalCode: a.PostalCode, Country: a.Country}
	}
	return out
}
