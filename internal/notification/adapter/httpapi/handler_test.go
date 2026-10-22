package httpapi_test

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/drew/microservice/internal/notification/adapter/httpapi"
	"github.com/drew/microservice/internal/notification/adapter/repository/memory"
	"github.com/drew/microservice/internal/notification/core/domain"
	"github.com/drew/microservice/internal/notification/core/service"
	"github.com/drew/microservice/internal/pkg/auth/authtest"
)

type clock struct{}

func (clock) Now() time.Time { return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC) }

func TestList(t *testing.T) {
	keys := authtest.New()
	repo := memory.New()
	_ = repo.Save(t.Context(), domain.Notification{ID: "e1", Audience: domain.AudienceCustomer, CustomerID: "alice", OrderID: "o1", Kind: domain.KindOrderConfirmed, Message: "hi"})
	_ = repo.Save(t.Context(), domain.Notification{ID: "a1", Audience: domain.AudienceAdmins, Kind: domain.KindLowStock, Message: "low"})
	mux := http.NewServeMux()
	httpapi.New(service.New(repo, nil, nil, clock{}), keys.Verifier, slog.New(slog.NewTextHandler(io.Discard, nil))).Register(mux)

	get := func(authorization, query string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/v1/notifications"+query, nil)
		if authorization != "" {
			req.Header.Set("Authorization", authorization)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	if rec := get("", ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("no token = %d, want 401", rec.Code)
	}
	if rec := get(keys.Bearer("bob"), "?customer_id=alice"); rec.Code != http.StatusForbidden {
		t.Errorf("other customer = %d, want 403", rec.Code)
	}
	adminAlerts := func(authz string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/v1/notifications/admin", nil)
		req.Header.Set("Authorization", authz)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}
	if rec := adminAlerts(keys.Bearer("alice")); rec.Code != http.StatusForbidden {
		t.Errorf("customer reads admin alerts = %d, want 403", rec.Code)
	}
	if rec := adminAlerts(keys.Bearer("ops", "admin")); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "low_stock") {
		t.Errorf("admin alerts = %d %s", rec.Code, rec.Body)
	}
	for name, rec := range map[string]*httptest.ResponseRecorder{
		"own":   get(keys.Bearer("alice"), ""),
		"admin": get(keys.Bearer("ops", "admin"), "?customer_id=alice"),
	} {
		var body struct {
			Notifications []struct{ ID, Kind, Message string } `json:"notifications"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", name, rec.Code, rec.Body)
		}
		if len(body.Notifications) != 1 || body.Notifications[0].Kind != "order_confirmed" {
			t.Errorf("%s: %+v", name, body.Notifications)
		}
	}
}
