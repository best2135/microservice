package httpapi_test

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/drew/microservice/internal/customer/adapter/httpapi"
	"github.com/drew/microservice/internal/customer/adapter/repository/memory"
	"github.com/drew/microservice/internal/customer/core/service"
	"github.com/drew/microservice/internal/pkg/auth/authtest"
	"github.com/drew/microservice/internal/pkg/clock"
)

func TestProfileFlow(t *testing.T) {
	keys := authtest.New()
	mux := http.NewServeMux()
	httpapi.New(service.New(memory.New(), clock.System{}), keys.Verifier, slog.New(slog.NewTextHandler(io.Discard, nil))).Register(mux)
	do := func(method, path, authz, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if authz != "" {
			req.Header.Set("Authorization", authz)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}
	alice := keys.Bearer("alice")

	if rec := do(http.MethodGet, "/v1/customers/me", "", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("no token = %d", rec.Code)
	}
	if rec := do(http.MethodGet, "/v1/customers/me", alice, ""); rec.Code != http.StatusNotFound {
		t.Fatalf("before profile = %d, want 404", rec.Code)
	}
	if rec := do(http.MethodPut, "/v1/customers/me", alice, `{"name":"Alice","email":"nope"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad email = %d, want 400", rec.Code)
	}
	body := `{"name":"Alice","email":"alice@example.com","shipping_address":{"name":"Alice","line1":"1 Main St","city":"Berlin","postal_code":"10115","country":"de"}}`
	if rec := do(http.MethodPut, "/v1/customers/me", alice, body); rec.Code != http.StatusOK {
		t.Fatalf("put = %d %s", rec.Code, rec.Body)
	}

	rec := do(http.MethodGet, "/v1/customers/me", alice, "")
	var got struct {
		ID              string `json:"id"`
		ShippingAddress struct {
			Country string `json:"country"`
		} `json:"shipping_address"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || got.ID != "alice" || got.ShippingAddress.Country != "DE" {
		t.Fatalf("get me = %d %s", rec.Code, rec.Body)
	}
	if rec := do(http.MethodGet, "/v1/customers/alice", keys.Bearer("bob"), ""); rec.Code != http.StatusForbidden {
		t.Fatalf("bob reads alice = %d, want 403", rec.Code)
	}
	if rec := do(http.MethodGet, "/v1/customers/alice", keys.Bearer("ops", "admin"), ""); rec.Code != http.StatusOK {
		t.Fatalf("admin reads alice = %d", rec.Code)
	}
}
