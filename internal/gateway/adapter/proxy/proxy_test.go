package proxy_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/drew/microservice/internal/gateway/adapter/proxy"
	"github.com/drew/microservice/internal/gateway/core/domain"
	"github.com/drew/microservice/internal/pkg/httpx"
)

// echo is a fake service that reports what reached it.
func echo(t *testing.T, name string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/cart/checkout" {
			w.Header().Set("Location", "http://"+r.Host+"/v1/orders/o-42") // an internal URL
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]string{
			"service": name, "path": r.URL.RequestURI(), "auth": r.Header.Get("Authorization"),
			"xff": r.Header.Get("X-Forwarded-For"), "request_id": r.Header.Get(httpx.RequestIDHeader),
		})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func setup(t *testing.T) (http.Handler, map[string]*url.URL) {
	t.Helper()
	upstreams := map[string]*url.URL{}
	for _, svc := range []string{"order", "inventory", "cart", "customer", "payment", "shipping", "notification"} {
		upstreams[svc], _ = url.Parse(echo(t, svc).URL)
	}
	mux := http.NewServeMux()
	if err := proxy.Register(mux, domain.Routes, upstreams, http.DefaultTransport, slog.New(slog.NewTextHandler(io.Discard, nil))); err != nil {
		t.Fatal(err)
	}
	return httpx.RequestID()(mux), upstreams
}

func call(h http.Handler, req *http.Request) (*httptest.ResponseRecorder, map[string]string) {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var got map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &got)
	return rec, got
}

func TestRoutesToTheOwningService(t *testing.T) {
	h, _ := setup(t)
	for path, want := range map[string]string{
		"/v1/orders":                "order",
		"/v1/orders/o1/cancel":      "order",
		"/v1/coupons":               "order",
		"/v1/products?limit=5":      "inventory",
		"/v1/cart/items/kb":         "cart",
		"/v1/customers/me":          "customer",
		"/v1/payments?order_id=o1":  "payment",
		"/v1/shipments?order_id=o1": "shipping",
		"/v1/notifications/admin":   "notification",
	} {
		rec, got := call(h, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != 200 || got["service"] != want || got["path"] != path {
			t.Errorf("%s → %d %v, want %s with the path and query intact", path, rec.Code, got, want)
		}
	}
	for _, path := range []string{"/readyz", "/v1/ordersX", "/internal/debug", "/v1"} {
		if rec, _ := call(h, httptest.NewRequest(http.MethodGet, path, nil)); rec.Code != http.StatusNotFound {
			t.Errorf("%s: %d, want 404 (not part of the public API)", path, rec.Code)
		}
	}
}

func TestForwardedHeaders(t *testing.T) {
	h, _ := setup(t)
	req := httptest.NewRequest(http.MethodGet, "/v1/orders/o1", nil)
	req.RemoteAddr = "203.0.113.5:1234"
	req.Header.Set("Authorization", "Bearer abc")
	req.Header.Set("X-Forwarded-For", "6.6.6.6") // spoofed by the client
	req.Header.Set(httpx.RequestIDHeader, "req-1")

	_, got := call(h, req)
	if got["auth"] != "Bearer abc" {
		t.Errorf("Authorization = %q, want it forwarded untouched (the service verifies it)", got["auth"])
	}
	if got["xff"] != "203.0.113.5" {
		t.Errorf("X-Forwarded-For = %q, want only the real peer", got["xff"])
	}
	if got["request_id"] != "req-1" {
		t.Errorf("X-Request-ID = %q", got["request_id"])
	}
}

func TestRewritesInternalLocation(t *testing.T) {
	h, _ := setup(t)
	rec, _ := call(h, httptest.NewRequest(http.MethodPost, "/v1/cart/checkout", nil))
	if loc := rec.Header().Get("Location"); loc != "/v1/orders/o-42" {
		t.Errorf("Location = %q, want a path the client can follow through the gateway", loc)
	}
}

func TestUpstreamDown(t *testing.T) {
	_, upstreams := setup(t)
	dead := httptest.NewServer(nil)
	dead.Close()
	upstreams["payment"], _ = url.Parse(dead.URL)
	mux := http.NewServeMux()
	_ = proxy.Register(mux, domain.Routes, upstreams, http.DefaultTransport, slog.New(slog.NewTextHandler(io.Discard, nil)))

	rec, _ := call(mux, httptest.NewRequest(http.MethodGet, "/v1/payments?order_id=o1", nil))
	if rec.Code != http.StatusBadGateway || rec.Header().Get("Retry-After") == "" ||
		!strings.Contains(rec.Body.String(), "payment service unavailable") {
		t.Errorf("dead upstream: %d %v %s", rec.Code, rec.Header(), rec.Body)
	}

	// A client that gave up isn't an upstream failure worth a 502.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	rec, _ = call(mux, httptest.NewRequest(http.MethodGet, "/v1/payments?order_id=o1", nil).WithContext(ctx))
	if rec.Code == http.StatusBadGateway {
		t.Error("a cancelled request was reported as 502")
	}
}

func TestRegisterNeedsEveryUpstream(t *testing.T) {
	err := proxy.Register(http.NewServeMux(), domain.Routes, map[string]*url.URL{}, http.DefaultTransport, slog.Default())
	if err == nil || !strings.Contains(err.Error(), "no upstream URL") {
		t.Errorf("err = %v", err)
	}
}
