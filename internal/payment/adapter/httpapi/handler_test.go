package httpapi_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/drew/microservice/internal/payment/adapter/httpapi"
	"github.com/drew/microservice/internal/payment/adapter/provider"
	"github.com/drew/microservice/internal/payment/adapter/repository/memory"
	"github.com/drew/microservice/internal/payment/core/service"
	"github.com/drew/microservice/internal/pkg/auth/authtest"
	"github.com/drew/microservice/internal/pkg/clock"
)

func TestGetPayment(t *testing.T) {
	keys := authtest.New()
	svc := service.New(memory.New(), &provider.Fake{}, clock.System{})
	_, _ = svc.RecordIntent(context.Background(), "o1", "alice", 4999)
	mux := http.NewServeMux()
	httpapi.New(svc, keys.Verifier, slog.New(slog.NewTextHandler(io.Discard, nil))).Register(mux)
	get := func(authz, query string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/v1/payments"+query, nil)
		if authz != "" {
			req.Header.Set("Authorization", authz)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}
	tests := []struct {
		name, authz, query string
		want               int
	}{
		{"no token", "", "?order_id=o1", http.StatusUnauthorized},
		{"no order id", keys.Bearer("alice"), "", http.StatusBadRequest},
		{"owner", keys.Bearer("alice"), "?order_id=o1", http.StatusOK},
		{"stranger", keys.Bearer("bob"), "?order_id=o1", http.StatusNotFound},
		{"admin", keys.Bearer("ops", "admin"), "?order_id=o1", http.StatusOK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := get(tt.authz, tt.query)
			if rec.Code != tt.want {
				t.Fatalf("status = %d, want %d", rec.Code, tt.want)
			}
			if tt.want == http.StatusOK && !strings.Contains(rec.Body.String(), `"status":"AWAITING_STOCK"`) {
				t.Errorf("body = %s", rec.Body)
			}
		})
	}
}
