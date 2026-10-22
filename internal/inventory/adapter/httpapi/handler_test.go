package httpapi_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/drew/microservice/internal/inventory/adapter/httpapi"
	"github.com/drew/microservice/internal/inventory/core/domain"
	"github.com/drew/microservice/internal/inventory/core/port"
	"github.com/drew/microservice/internal/pkg/auth/authtest"
)

// stubService is a hand-written test double for the driving port. The HTTP
// adapter is tested in isolation: only translation and status mapping matter.
type stubService struct {
	port.InventoryService // nil: panics if a method we didn't stub is called

	create func(port.CreateProductInput) (domain.Product, error)
	get    func(string) (domain.Product, error)
	list   func() ([]domain.Product, error)
}

func (s stubService) CreateProduct(_ context.Context, in port.CreateProductInput) (domain.Product, error) {
	return s.create(in)
}
func (s stubService) GetProduct(_ context.Context, id string) (domain.Product, error) {
	return s.get(id)
}
func (s stubService) ListProducts(context.Context) ([]domain.Product, error) { return s.list() }

var keys = authtest.New()

// serve sends the request as an admin.
func serve(t *testing.T, svc port.InventoryService, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	return serveAs(t, svc, keys.Bearer("ops", "admin"), method, path, body)
}

func serveAs(t *testing.T, svc port.InventoryService, authorization, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	mux := http.NewServeMux()
	httpapi.New(svc, keys.Verifier, slog.New(slog.NewTextHandler(io.Discard, nil))).Register(mux)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	mux.ServeHTTP(rec, req)
	return rec
}

func TestAuthorization(t *testing.T) {
	svc := stubService{
		list:   func() ([]domain.Product, error) { return nil, nil },
		create: func(port.CreateProductInput) (domain.Product, error) { return domain.Product{ID: "p1"}, nil },
	}
	body := `{"name":"Desk","price_cents":100,"stock":1}`
	tests := []struct {
		name, authorization, method, path string
		want                              int
	}{
		{"catalogue is public", "", http.MethodGet, "/v1/products", http.StatusOK},
		{"create needs a token", "", http.MethodPost, "/v1/products", http.StatusUnauthorized},
		{"create needs admin", keys.Bearer("alice"), http.MethodPost, "/v1/products", http.StatusForbidden},
		{"admin may create", keys.Bearer("ops", "admin"), http.MethodPost, "/v1/products", http.StatusCreated},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if rec := serveAs(t, svc, tt.authorization, tt.method, tt.path, body); rec.Code != tt.want {
				t.Fatalf("status = %d, want %d", rec.Code, tt.want)
			}
		})
	}
}

func TestCreateProduct(t *testing.T) {
	var got port.CreateProductInput
	svc := stubService{create: func(in port.CreateProductInput) (domain.Product, error) {
		got = in
		return domain.Product{ID: "p1", Name: in.Name, PriceCents: in.PriceCents, Stock: in.Stock}, nil
	}}

	rec := serve(t, svc, http.MethodPost, "/v1/products", `{"name":"Desk","price_cents":19900,"stock":4}`)

	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body)
	}
	if loc := rec.Header().Get("Location"); loc != "/v1/products/p1" {
		t.Errorf("Location = %q", loc)
	}
	if got != (port.CreateProductInput{Name: "Desk", PriceCents: 19900, Stock: 4, LowStockThreshold: domain.DefaultLowStockThreshold}) {
		t.Errorf("service received %+v (threshold must default)", got)
	}
	serve(t, svc, http.MethodPost, "/v1/products", `{"name":"Desk","price_cents":1,"stock":4,"low_stock_threshold":0}`)
	if got.LowStockThreshold != 0 {
		t.Errorf("explicit 0 threshold became %d", got.LowStockThreshold)
	}
	var body map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if body["id"] != "p1" || body["price_cents"] != float64(19900) {
		t.Errorf("body = %v", body)
	}
}

func TestCreateProduct_BadJSON(t *testing.T) {
	rec := serve(t, stubService{}, http.MethodPost, "/v1/products", `{"name":`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d", rec.Code)
	}
}

func TestGetProduct_ErrorMapping(t *testing.T) {
	tests := []struct {
		err  error
		want int
	}{
		{nil, http.StatusOK},
		{domain.ErrNotFound, http.StatusNotFound},
		{domain.ErrInvalidArgument, http.StatusBadRequest},
		{domain.ErrAlreadyExists, http.StatusConflict},
		{errors.New("db exploded"), http.StatusInternalServerError},
	}
	for _, tt := range tests {
		t.Run(http.StatusText(tt.want), func(t *testing.T) {
			var gotID string
			svc := stubService{get: func(id string) (domain.Product, error) {
				gotID = id
				return domain.Product{ID: id}, tt.err
			}}
			rec := serve(t, svc, http.MethodGet, "/v1/products/abc", "")
			if rec.Code != tt.want {
				t.Errorf("status = %d, want %d", rec.Code, tt.want)
			}
			if gotID != "abc" {
				t.Errorf("path value = %q", gotID)
			}
			if tt.want == http.StatusInternalServerError && strings.Contains(rec.Body.String(), "exploded") {
				t.Error("internal error details leaked to client")
			}
		})
	}
}

func TestListProducts(t *testing.T) {
	svc := stubService{list: func() ([]domain.Product, error) {
		return []domain.Product{{ID: "a"}, {ID: "b"}}, nil
	}}
	rec := serve(t, svc, http.MethodGet, "/v1/products", "")

	var body struct {
		Products []map[string]any `json:"products"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK || len(body.Products) != 2 {
		t.Fatalf("status = %d, products = %v", rec.Code, body.Products)
	}
}

func TestMethodNotAllowed(t *testing.T) {
	rec := serve(t, stubService{}, http.MethodDelete, "/v1/products/abc", "")
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d", rec.Code)
	}
}
