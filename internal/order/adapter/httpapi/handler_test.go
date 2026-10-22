package httpapi_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/drew/microservice/internal/order/adapter/httpapi"
	"github.com/drew/microservice/internal/order/core/domain"
	"github.com/drew/microservice/internal/order/core/port"
	"github.com/drew/microservice/internal/pkg/auth/authtest"
	"github.com/drew/microservice/internal/pkg/httpx"
)

// stubService implements port.OrderService with per-method funcs.
type stubService struct {
	create func(port.CreateOrderInput) (domain.Order, error)
	get    func(string) (domain.Order, error)
	cancel func(string) (domain.Order, error)
	list   func(limit int) ([]domain.Order, error)
	actors *[]domain.Actor // records who called Get/Cancel
}

func (s stubService) CreateOrder(_ context.Context, in port.CreateOrderInput) (domain.Order, error) {
	return s.create(in)
}
func (s stubService) GetOrder(_ context.Context, a domain.Actor, id string) (domain.Order, error) {
	s.record(a)
	return s.get(id)
}
func (s stubService) CancelOrder(_ context.Context, a domain.Actor, id string) (domain.Order, error) {
	s.record(a)
	return s.cancel(id)
}
func (s stubService) ListOrders(_ context.Context, a domain.Actor, limit int) ([]domain.Order, error) {
	s.record(a)
	return s.list(limit)
}
func (s stubService) HandleSagaEvent(context.Context, string, domain.SagaEvent) (domain.Order, domain.Outcome, error) {
	panic("not called over HTTP")
}
func (s stubService) CreateCoupon(_ context.Context, a domain.Actor, in domain.CouponInput) (domain.Coupon, error) {
	if !a.Admin {
		return domain.Coupon{}, domain.ErrForbidden
	}
	return domain.Coupon{Code: in.Code, PercentOff: in.PercentOff, ExpiresAt: in.ExpiresAt, MaxRedemptions: in.MaxRedemptions}, nil
}
func (s stubService) ListCoupons(context.Context, domain.Actor) ([]domain.Coupon, error) {
	return nil, nil
}
func (s stubService) record(a domain.Actor) {
	if s.actors != nil {
		*s.actors = append(*s.actors, a)
	}
}

var sample = domain.Order{
	ID:         "o1",
	CustomerID: "c1",
	Status:     domain.StatusConfirmed,
	Items:      []domain.Item{{ProductID: "kb", Name: "Keyboard", Quantity: 2, UnitPriceCents: 1500}},
	CreatedAt:  time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
	UpdatedAt:  time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
}

var keys = authtest.New()

// do sends the request as customer c1.
func do(t *testing.T, svc port.OrderService, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	return doAs(t, svc, keys.Bearer("c1"), method, path, body)
}

func doAs(t *testing.T, svc port.OrderService, authorization, method, path, body string) *httptest.ResponseRecorder {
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

func TestCreateOrder(t *testing.T) {
	var got port.CreateOrderInput
	svc := stubService{create: func(in port.CreateOrderInput) (domain.Order, error) {
		got = in
		return sample, nil
	}}

	rec := do(t, svc, http.MethodPost, "/v1/orders",
		`{"items":[{"product_id":"kb","quantity":2}]}`)

	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, body = %s (placing is asynchronous: 202)", rec.Code, rec.Body)
	}
	if loc := rec.Header().Get("Location"); loc != "/v1/orders/o1" {
		t.Errorf("Location = %q", loc)
	}
	if got.CustomerID != "c1" || len(got.Lines) != 1 || got.Lines[0] != (domain.Line{ProductID: "kb", Quantity: 2}) {
		t.Errorf("service input = %+v", got)
	}

	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["total_cents"] != float64(3000) || body["status"] != "CONFIRMED" {
		t.Errorf("body = %v", body)
	}
	item := body["items"].([]any)[0].(map[string]any)
	if item["subtotal_cents"] != float64(3000) || item["name"] != "Keyboard" {
		t.Errorf("item = %v", item)
	}
}

func TestCreateOrder_RejectsBadBodies(t *testing.T) {
	for name, body := range map[string]string{
		"malformed":     `{`,
		"unknown field": `{"items":[],"coupon":"FREE"}`,
		"customer_id":   `{"customer_id":"someone-else","items":[{"product_id":"kb","quantity":1}]}`,
		"wrong type":    `{"items":[{"product_id":"kb","quantity":"two"}]}`,
		"empty":         ``,
	} {
		t.Run(name, func(t *testing.T) {
			rec := do(t, stubService{}, http.MethodPost, "/v1/orders", body)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d", rec.Code)
			}
			if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
				t.Errorf("content-type = %q", ct)
			}
		})
	}
}

func TestErrorMapping(t *testing.T) {
	tests := []struct {
		err  error
		want int
	}{
		{fmt.Errorf("%w: quantity", domain.ErrInvalidArgument), http.StatusBadRequest},
		{domain.ErrNotFound, http.StatusNotFound},
		{domain.ErrProductNotFound, http.StatusUnprocessableEntity},
		{domain.ErrCouponInvalid, http.StatusUnprocessableEntity},
		{domain.ErrCouponExhausted, http.StatusConflict},
		{domain.ErrInvalidState, http.StatusConflict},
		{domain.ErrInventoryUnavailable, http.StatusServiceUnavailable},
		{domain.ErrCustomerUnavailable, http.StatusServiceUnavailable},
		{domain.ErrNoShippingAddress, http.StatusUnprocessableEntity},
		{errors.New("secret db password in error"), http.StatusInternalServerError},
	}
	for _, tt := range tests {
		t.Run(tt.err.Error(), func(t *testing.T) {
			fail := func(string) (domain.Order, error) { return domain.Order{}, tt.err }
			svc := stubService{get: fail, cancel: fail}

			for _, req := range []struct{ method, path string }{
				{http.MethodGet, "/v1/orders/o1"},
				{http.MethodPost, "/v1/orders/o1/cancel"},
			} {
				rec := do(t, svc, req.method, req.path, "")
				if rec.Code != tt.want {
					t.Errorf("%s %s status = %d, want %d", req.method, req.path, rec.Code, tt.want)
				}
				var p httpx.Problem
				_ = json.Unmarshal(rec.Body.Bytes(), &p)
				if strings.Contains(p.Detail, "secret") {
					t.Error("internal error leaked to client")
				}
			}
		})
	}
}

func TestUnavailableSetsRetryAfter(t *testing.T) {
	svc := stubService{get: func(string) (domain.Order, error) { return domain.Order{}, domain.ErrInventoryUnavailable }}
	rec := do(t, svc, http.MethodGet, "/v1/orders/o1", "")
	if rec.Header().Get("Retry-After") == "" {
		t.Error("missing Retry-After header on 503")
	}
}

func TestGetAndCancel_PassPathID(t *testing.T) {
	var ids []string
	record := func(id string) (domain.Order, error) { ids = append(ids, id); return sample, nil }
	svc := stubService{get: record, cancel: record}

	if rec := do(t, svc, http.MethodGet, "/v1/orders/abc", ""); rec.Code != http.StatusOK {
		t.Fatalf("GET status = %d", rec.Code)
	}
	if rec := do(t, svc, http.MethodPost, "/v1/orders/xyz/cancel", ""); rec.Code != http.StatusOK {
		t.Fatalf("cancel status = %d", rec.Code)
	}
	if strings.Join(ids, ",") != "abc,xyz" {
		t.Errorf("ids = %v", ids)
	}
}

func TestListOrders(t *testing.T) {
	var limits []int
	var actors []domain.Actor
	svc := stubService{actors: &actors, list: func(limit int) ([]domain.Order, error) {
		limits = append(limits, limit)
		return []domain.Order{sample}, nil
	}}

	rec := do(t, svc, http.MethodGet, "/v1/orders?limit=5", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"orders":[{"id":"o1"`) {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body)
	}
	if rec := do(t, svc, http.MethodGet, "/v1/orders", ""); rec.Code != http.StatusOK {
		t.Fatalf("no limit: status = %d", rec.Code)
	}
	if fmt.Sprint(limits) != "[5 0]" || actors[0].ID != "c1" {
		t.Errorf("limits = %v, actors = %v; want [5 0] for c1 (0 = the core's maximum)", limits, actors)
	}
	for _, bad := range []string{"0", "-1", "ten"} {
		if rec := do(t, svc, http.MethodGet, "/v1/orders?limit="+bad, ""); rec.Code != http.StatusBadRequest {
			t.Errorf("limit=%s: status = %d, want 400", bad, rec.Code)
		}
	}
}

func TestRouting(t *testing.T) {
	tests := []struct {
		method, path string
		want         int
	}{
		{http.MethodDelete, "/v1/orders/o1", http.StatusMethodNotAllowed},
		{http.MethodGet, "/v1/orders/o1/cancel", http.StatusMethodNotAllowed},
		{http.MethodGet, "/v1/nope", http.StatusNotFound},
	}
	for _, tt := range tests {
		if rec := do(t, stubService{}, tt.method, tt.path, ""); rec.Code != tt.want {
			t.Errorf("%s %s = %d, want %d", tt.method, tt.path, rec.Code, tt.want)
		}
	}
}

func TestAuthentication(t *testing.T) {
	ok := func(string) (domain.Order, error) { return sample, nil }
	svc := stubService{get: ok, cancel: ok, create: func(port.CreateOrderInput) (domain.Order, error) { return sample, nil }}
	for _, req := range []struct{ method, path, body string }{
		{http.MethodPost, "/v1/orders", `{"items":[{"product_id":"kb","quantity":1}]}`},
		{http.MethodGet, "/v1/orders/o1", ""},
		{http.MethodPost, "/v1/orders/o1/cancel", ""},
	} {
		for name, header := range map[string]string{"no token": "", "bad token": "Bearer forged"} {
			if rec := doAs(t, svc, header, req.method, req.path, req.body); rec.Code != http.StatusUnauthorized {
				t.Errorf("%s %s with %s = %d, want 401", req.method, req.path, name, rec.Code)
			}
		}
	}
}

func TestActorComesFromToken(t *testing.T) {
	var actors []domain.Actor
	ok := func(string) (domain.Order, error) { return sample, nil }
	svc := stubService{get: ok, cancel: ok, actors: &actors}

	doAs(t, svc, keys.Bearer("alice"), http.MethodGet, "/v1/orders/o1", "")
	doAs(t, svc, keys.Bearer("boss", "admin"), http.MethodPost, "/v1/orders/o1/cancel", "")

	want := []domain.Actor{{ID: "alice"}, {ID: "boss", Admin: true}}
	if len(actors) != 2 || actors[0] != want[0] || actors[1] != want[1] {
		t.Fatalf("actors = %+v, want %+v", actors, want)
	}
}

func TestCoupons(t *testing.T) {
	body := `{"code":"SAVE10","percent_off":10,"expires_at":"2030-01-01T00:00:00Z","max_redemptions":5}`
	if rec := doAs(t, stubService{}, keys.Bearer("alice"), http.MethodPost, "/v1/coupons", body); rec.Code != http.StatusForbidden {
		t.Fatalf("customer creates coupon: %d, want 403", rec.Code)
	}
	rec := doAs(t, stubService{}, keys.Bearer("ops", "admin"), http.MethodPost, "/v1/coupons", body)
	if rec.Code != http.StatusCreated || !strings.Contains(rec.Body.String(), `"code":"SAVE10"`) {
		t.Fatalf("admin creates coupon: %d %s", rec.Code, rec.Body)
	}
}

func TestCreateOrder_PassesCoupon(t *testing.T) {
	var got port.CreateOrderInput
	svc := stubService{create: func(in port.CreateOrderInput) (domain.Order, error) { got = in; return sample, nil }}
	do(t, svc, http.MethodPost, "/v1/orders", `{"items":[{"product_id":"kb","quantity":1}],"coupon_code":"save10"}`)
	if got.CouponCode != "save10" {
		t.Fatalf("coupon = %q", got.CouponCode)
	}
}
