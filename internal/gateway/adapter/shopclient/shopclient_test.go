package shopclient_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/drew/microservice/internal/gateway/adapter/shopclient"
	"github.com/drew/microservice/internal/gateway/core/domain"
	"github.com/drew/microservice/internal/pkg/auth"
	"github.com/drew/microservice/internal/pkg/httpx"
	inventoryv1 "github.com/drew/microservice/pkg/pb/inventory/v1"
)

// fakeInventory answers GetProducts from a fixed catalogue; one unknown ID
// fails the whole call, like the real service.
type fakeInventory struct {
	inventoryv1.InventoryServiceClient
	err   error
	calls int
}

func (f *fakeInventory) GetProducts(_ context.Context, in *inventoryv1.GetProductsRequest, _ ...grpc.CallOption) (*inventoryv1.GetProductsResponse, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	out := &inventoryv1.GetProductsResponse{}
	for _, id := range in.GetIds() {
		if id != "kb" {
			return nil, status.Error(codes.NotFound, "product not found: "+id)
		}
		out.Products = append(out.Products, &inventoryv1.Product{Id: "kb", Name: "Keyboard", PriceCents: 4999, Stock: 3, LowStockThreshold: 5})
	}
	return out, nil
}

type seen struct{ auth, idempotency, requestID, method, uri string }

// services is one fake standing in for every service; tests set its reply.
func services(t *testing.T, status int, body string) (*shopclient.Client, *seen, *fakeInventory) {
	t.Helper()
	s := &seen{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*s = seen{r.Header.Get("Authorization"), r.Header.Get("Idempotency-Key"), r.Header.Get(httpx.RequestIDHeader), r.Method, r.URL.RequestURI()}
		if r.URL.Path == "/v1/products/kb" {
			_, _ = w.Write([]byte(`{"id":"kb","name":"Keyboard","price_cents":4999,"stock":3,"low_stock_threshold":5}`))
			return
		}
		if r.URL.Path == "/v1/products/gone" {
			httpx.WriteProblem(w, http.StatusNotFound, "product not found")
			return
		}
		if status >= 400 {
			httpx.WriteProblem(w, status, body)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	u := srv.URL
	inv := &fakeInventory{}
	return shopclient.New(shopclient.URLs{Order: u, Inventory: u, Cart: u, Customer: u, Payment: u, Shipping: u, Notification: u},
		&http.Client{Timeout: 5 * time.Second}, inv), s, inv
}

func asAlice() context.Context {
	return auth.WithToken(context.Background(), "alice-token")
}

func TestCallsAsTheUser(t *testing.T) {
	c, s, _ := services(t, http.StatusAccepted, `{
		"id":"o1","customer_id":"alice","status":"PENDING","items":[{"product_id":"kb","name":"Keyboard","quantity":2,"unit_price_cents":4999,"subtotal_cents":9998}],
		"subtotal_cents":9998,"discount_cents":0,"total_cents":9998,
		"shipping_address":{"name":"A","line1":"1 St","city":"Oxford","postal_code":"OX1","country":"GB"},
		"created_at":"2026-05-01T12:00:00Z","updated_at":"2026-05-01T12:00:00Z"}`)

	o, err := c.PlaceOrder(asAlice(), domain.PlaceOrderInput{Items: []domain.OrderLine{{ProductID: "kb", Quantity: 2}}, IdempotencyKey: "k1"})
	if err != nil {
		t.Fatal(err)
	}
	if s.auth != "Bearer alice-token" || s.idempotency != "k1" || s.method != http.MethodPost || s.uri != "/v1/orders" {
		t.Errorf("request = %+v", s)
	}
	if o.ID != "o1" || o.Status != domain.OrderPending || o.Items[0].SubtotalCents != 9998 ||
		o.ShippingAddress.City != "Oxford" || !o.CreatedAt.Equal(time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)) {
		t.Errorf("order = %+v", o)
	}

	if _, err := c.Products(context.Background()); err == nil && s.auth != "" {
		t.Errorf("anonymous call sent Authorization %q", s.auth)
	}
}

func TestErrorsCarryTheServicesReason(t *testing.T) {
	for _, tt := range []struct {
		status int
		kind   error
		detail string
	}{
		{http.StatusBadRequest, domain.ErrInvalidInput, "items must not be empty"},
		{http.StatusUnprocessableEntity, domain.ErrInvalidInput, "add a shipping address first"},
		{http.StatusUnauthorized, domain.ErrUnauthenticated, "invalid or expired token"},
		{http.StatusForbidden, domain.ErrForbidden, "requires role admin"},
		{http.StatusNotFound, domain.ErrNotFound, "order not found"},
		{http.StatusConflict, domain.ErrConflict, "coupon used up"},
		{http.StatusServiceUnavailable, domain.ErrUnavailable, ""},
	} {
		c, _, _ := services(t, tt.status, tt.detail)
		_, err := c.Order(asAlice(), "o1")
		var be *domain.BackendError
		if !errors.Is(err, tt.kind) || !errors.As(err, &be) || be.Detail != tt.detail {
			t.Errorf("%d: err = %v, want %v with detail %q", tt.status, err, tt.kind, tt.detail)
		}
	}

	// A 500's detail is internal: it must not become a user-facing message.
	c, _, _ := services(t, http.StatusInternalServerError, "pq: connection refused")
	_, err := c.Order(asAlice(), "o1")
	var be *domain.BackendError
	if err == nil || errors.As(err, &be) {
		t.Errorf("500: err = %v, want a plain (internal) error", err)
	}

	// Nobody listening at all.
	dead := shopclient.New(shopclient.URLs{Order: "http://127.0.0.1:1"}, &http.Client{Timeout: time.Second}, nil)
	if _, err := dead.Order(asAlice(), "o1"); !errors.Is(err, domain.ErrUnavailable) {
		t.Errorf("unreachable: err = %v, want ErrUnavailable", err)
	}
}

func TestProductsByID(t *testing.T) {
	c, _, inv := services(t, 200, `{}`)
	got, err := c.ProductsByID(context.Background(), []string{"kb", "kb"})
	if err != nil || got["kb"].Name != "Keyboard" || got["kb"].LowStockThreshold != 5 || inv.calls != 1 {
		t.Fatalf("batch = %v, %v (calls %d)", got, err, inv.calls)
	}

	// One unknown ID would sink the batch; the rest still resolve.
	got, err = c.ProductsByID(context.Background(), []string{"kb", "gone"})
	if err != nil || len(got) != 1 || got["kb"].PriceCents != 4999 {
		t.Fatalf("with an unknown ID = %v, %v", got, err)
	}

	inv.err = status.Error(codes.Unavailable, "connection refused")
	if _, err := c.ProductsByID(context.Background(), []string{"kb"}); !errors.Is(err, domain.ErrUnavailable) {
		t.Errorf("inventory down: err = %v", err)
	}
}

func TestDecodesEachService(t *testing.T) {
	c, s, _ := services(t, 200, `{"order_id":"o1","status":"SHIPPED","carrier":"Owl Post","tracking_number":"OWL1",
		"next_step_at":"2026-05-01T12:00:10Z","updated_at":"2026-05-01T12:00:00Z"}`)
	sh, err := c.Shipment(asAlice(), "o 1&x")
	if err != nil || sh.Status != domain.ShipmentShipped || sh.NextStepAt == nil || sh.TrackingNumber != "OWL1" {
		t.Fatalf("shipment = %+v, %v", sh, err)
	}
	if s.uri != "/v1/shipments?order_id=o+1%26x" {
		t.Errorf("query not escaped: %s", s.uri)
	}

	c, _, _ = services(t, 200, `{"notifications":[{"id":"n1","order_id":"o1","kind":"order_shipped","message":"On its way","created_at":"2026-05-01T12:00:00Z"}]}`)
	ns, err := c.Notifications(asAlice())
	if err != nil || len(ns) != 1 || ns[0].Kind != "order_shipped" {
		t.Fatalf("notifications = %+v, %v", ns, err)
	}

	c, s, _ = services(t, http.StatusNoContent, "")
	if err := c.ClearCart(asAlice()); err != nil || s.method != http.MethodDelete {
		t.Fatalf("clear cart: %v, %+v", err, s)
	}
}
