// Package httpapi is the driving REST adapter for the inventory service, built
// on the standard library's method- and wildcard-aware ServeMux (Go 1.22+).
package httpapi

import (
	"errors"
	"log/slog"
	"net/http"

	"github.com/drew/microservice/internal/inventory/core/domain"
	"github.com/drew/microservice/internal/inventory/core/port"
	"github.com/drew/microservice/internal/pkg/auth"
	"github.com/drew/microservice/internal/pkg/httpx"
)

// Handler exposes InventoryService over HTTP/JSON.
type Handler struct {
	svc    port.InventoryService
	authn  auth.Authenticator
	logger *slog.Logger
}

// New returns a Handler backed by svc.
func New(svc port.InventoryService, authn auth.Authenticator, logger *slog.Logger) *Handler {
	return &Handler{svc: svc, authn: authn, logger: logger}
}

// Register mounts the routes on mux. Browsing the catalogue is public;
// changing it requires the admin role.
func (h *Handler) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/products", h.listProducts)
	mux.Handle("POST /v1/products", auth.Require(h.authn, auth.RoleAdmin)(http.HandlerFunc(h.createProduct)))
	mux.HandleFunc("GET /v1/products/{id}", h.getProduct)
}

// productDTO is the wire format. Keeping it separate from domain.Product means
// the JSON contract can't change by accident when the domain evolves.
type productDTO struct {
	ID                string `json:"id"`
	Name              string `json:"name"`
	PriceCents        int64  `json:"price_cents"`
	Stock             int    `json:"stock"`
	LowStockThreshold int    `json:"low_stock_threshold"`
}

type createProductRequest struct {
	Name       string `json:"name"`
	PriceCents int64  `json:"price_cents"`
	Stock      int    `json:"stock"`
	// Optional; defaults to domain.DefaultLowStockThreshold. 0 disables alerts.
	LowStockThreshold *int `json:"low_stock_threshold"`
}

func (h *Handler) listProducts(w http.ResponseWriter, r *http.Request) {
	products, err := h.svc.ListProducts(r.Context())
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	out := make([]productDTO, 0, len(products))
	for _, p := range products {
		out = append(out, toDTO(p))
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"products": out})
}

func (h *Handler) createProduct(w http.ResponseWriter, r *http.Request) {
	var req createProductRequest
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.WriteProblem(w, http.StatusBadRequest, err.Error())
		return
	}
	threshold := domain.DefaultLowStockThreshold
	if req.LowStockThreshold != nil {
		threshold = *req.LowStockThreshold
	}
	p, err := h.svc.CreateProduct(r.Context(), port.CreateProductInput{
		Name: req.Name, PriceCents: req.PriceCents, Stock: req.Stock, LowStockThreshold: threshold,
	})
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	w.Header().Set("Location", "/v1/products/"+p.ID)
	httpx.WriteJSON(w, http.StatusCreated, toDTO(p))
}

func (h *Handler) getProduct(w http.ResponseWriter, r *http.Request) {
	p, err := h.svc.GetProduct(r.Context(), r.PathValue("id"))
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, toDTO(p))
}

// writeError maps domain errors to HTTP status codes in one place.
func (h *Handler) writeError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, domain.ErrInvalidArgument):
		httpx.WriteProblem(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, domain.ErrNotFound):
		httpx.WriteProblem(w, http.StatusNotFound, err.Error())
	case errors.Is(err, domain.ErrAlreadyExists), errors.Is(err, domain.ErrInsufficientStock):
		httpx.WriteProblem(w, http.StatusConflict, err.Error())
	default:
		h.logger.ErrorContext(r.Context(), "request failed", slog.Any("error", err))
		httpx.WriteProblem(w, http.StatusInternalServerError, "internal server error")
	}
}

func toDTO(p domain.Product) productDTO {
	return productDTO{ID: p.ID, Name: p.Name, PriceCents: p.PriceCents, Stock: p.Stock, LowStockThreshold: p.LowStockThreshold}
}
