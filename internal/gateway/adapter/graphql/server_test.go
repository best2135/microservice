package graphql_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	coderws "github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	tracenoop "go.opentelemetry.io/otel/trace/noop"

	"github.com/drew/microservice/internal/gateway/adapter/edge"
	"github.com/drew/microservice/internal/gateway/adapter/graphql"
	"github.com/drew/microservice/internal/gateway/core/domain"
	"github.com/drew/microservice/internal/gateway/core/live"
	"github.com/drew/microservice/internal/gateway/core/port"
	"github.com/drew/microservice/internal/gateway/core/ratelimit"
	"github.com/drew/microservice/internal/gateway/core/service"
	"github.com/drew/microservice/internal/pkg/auth"
	"github.com/drew/microservice/internal/pkg/auth/authtest"
)

var keys = authtest.New()

var t0 = time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)

// fakeShop answers only for alice's token and counts the calls that
// batching should save.
type fakeShop struct {
	port.Shop
	mu            sync.Mutex
	orders        map[string]domain.Order
	productCalls  [][]string
	notesCalls    int
	placeErr      error
	paymentStatus domain.PaymentStatus
}

func newFakeShop() *fakeShop {
	items := []domain.OrderItem{{ProductID: "kb", Name: "Keyboard", Quantity: 1, UnitPriceCents: 4999, SubtotalCents: 4999},
		{ProductID: "mouse", Name: "Mouse", Quantity: 2, UnitPriceCents: 1999, SubtotalCents: 3998}}
	return &fakeShop{orders: map[string]domain.Order{
		"o1": {ID: "o1", Status: domain.OrderPending, Items: items, TotalCents: 8997, UpdatedAt: t0},
		"o2": {ID: "o2", Status: domain.OrderDelivered, Items: items[:1], TotalCents: 4999, UpdatedAt: t0},
	}}
}

func caller(ctx context.Context) error {
	if p, ok := auth.FromContext(ctx); !ok || p.Subject != "alice" {
		return &domain.BackendError{Kind: domain.ErrUnauthenticated, Detail: "missing bearer token"}
	}
	return nil
}

func (f *fakeShop) Order(ctx context.Context, id string) (domain.Order, error) {
	if err := caller(ctx); err != nil {
		return domain.Order{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	o, ok := f.orders[id]
	if !ok {
		return domain.Order{}, &domain.BackendError{Kind: domain.ErrNotFound, Detail: "order not found"}
	}
	return o, nil
}

func (f *fakeShop) Orders(ctx context.Context, limit int) ([]domain.Order, error) {
	if err := caller(ctx); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return []domain.Order{f.orders["o1"], f.orders["o2"]}, nil
}

func (f *fakeShop) ProductsByID(_ context.Context, ids []string) (map[string]domain.Product, error) {
	f.mu.Lock()
	f.productCalls = append(f.productCalls, ids)
	f.mu.Unlock()
	out := map[string]domain.Product{}
	for _, id := range ids {
		if id != "gone" {
			out[id] = domain.Product{ID: id, Name: strings.ToUpper(id), Stock: 2, LowStockThreshold: 5}
		}
	}
	return out, nil
}

func (f *fakeShop) Payment(_ context.Context, id string) (domain.Payment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if id != "o2" && f.paymentStatus == "" {
		return domain.Payment{}, domain.ErrNotFound
	}
	st := f.paymentStatus
	if id == "o2" {
		st = domain.PaymentCharged
	}
	return domain.Payment{OrderID: id, Status: st, AmountCents: 4999}, nil
}

func (f *fakeShop) Shipment(context.Context, string) (domain.Shipment, error) {
	return domain.Shipment{}, domain.ErrNotFound
}

func (f *fakeShop) Notifications(ctx context.Context) ([]domain.Notification, error) {
	f.mu.Lock()
	f.notesCalls++
	f.mu.Unlock()
	return []domain.Notification{{ID: "n1", OrderID: "o2", Kind: "order_delivered"}, {ID: "n2", OrderID: "o9"}}, nil
}

func (f *fakeShop) PlaceOrder(ctx context.Context, in domain.PlaceOrderInput) (domain.Order, error) {
	if f.placeErr != nil {
		return domain.Order{}, f.placeErr
	}
	return domain.Order{ID: "o3", Status: domain.OrderPending, CouponCode: in.CouponCode}, nil
}

func (f *fakeShop) set(id string, s domain.OrderStatus) {
	f.mu.Lock()
	defer f.mu.Unlock()
	o := f.orders[id]
	o.Status, o.UpdatedAt = s, o.UpdatedAt.Add(time.Second)
	f.orders[id] = o
}

type harness struct {
	shop *fakeShop
	hub  *live.Hub
	srv  *httptest.Server
}

func newHarness(t *testing.T, mutate ...func(*graphql.ServerConfig)) *harness {
	t.Helper()
	h := &harness{shop: newFakeShop(), hub: live.NewHub()}
	cfg := graphql.ServerConfig{
		Shop: h.shop, Auth: keys.Verifier,
		Watcher: service.NewWatcher(h.shop, h.hub, service.WatchConfig{Settle: 10 * time.Millisecond, Resync: time.Hour}),
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
		Tracer:  tracenoop.NewTracerProvider(), Meter: metricnoop.NewMeterProvider(),
		Introspection: true, ComplexityLimit: 500,
	}
	for _, m := range mutate {
		m(&cfg)
	}
	gql, err := graphql.NewHandler(cfg)
	if err != nil {
		t.Fatal(err)
	}
	guard := edge.Guard(edge.GuardConfig{Auth: keys.Verifier, Limiter: ratelimit.New(0, 1, time.Now), ClientIP: edge.ClientIP("")})
	h.srv = httptest.NewServer(guard(gql))
	t.Cleanup(h.srv.Close)
	return h
}

type gqlResponse struct {
	Data   map[string]json.RawMessage `json:"data"`
	Errors []struct {
		Message    string         `json:"message"`
		Path       []any          `json:"path"`
		Extensions map[string]any `json:"extensions"`
	} `json:"errors"`
}

func (h *harness) query(t *testing.T, token, query string, vars map[string]any) gqlResponse {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"query": query, "variables": vars})
	req, _ := http.NewRequest(http.MethodPost, h.srv.URL, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out gqlResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("status %d: %v", resp.StatusCode, err)
	}
	return out
}

func TestOrdersQuery_BatchesProductsAndNotifications(t *testing.T) {
	h := newHarness(t)
	resp := h.query(t, keys.Token("alice"), `query MyOrders {
		orders { id status totalCents
			items { name product { id stock lowStock } }
			payment { status } shipment { status }
			notifications { kind } } }`, nil)
	if len(resp.Errors) > 0 {
		t.Fatalf("errors: %+v", resp.Errors)
	}
	var orders []struct {
		ID, Status string
		Items      []struct {
			Name    string
			Product struct {
				ID       string
				Stock    int
				LowStock bool
			}
		}
		Payment       *struct{ Status string }
		Shipment      *struct{ Status string }
		Notifications []struct{ Kind string }
	}
	if err := json.Unmarshal(resp.Data["orders"], &orders); err != nil {
		t.Fatal(err)
	}
	if len(orders) != 2 || orders[0].Status != "PENDING" || orders[0].Items[1].Product.ID != "mouse" || !orders[0].Items[1].Product.LowStock {
		t.Fatalf("orders = %+v", orders)
	}
	if orders[0].Payment != nil || orders[1].Payment == nil || orders[1].Payment.Status != "CHARGED" || orders[1].Shipment != nil {
		t.Errorf("payment/shipment: not-yet-known ones should be null: %+v", orders)
	}
	if len(orders[1].Notifications) != 1 || orders[1].Notifications[0].Kind != "order_delivered" || len(orders[0].Notifications) != 0 {
		t.Errorf("notifications not filtered per order: %+v", orders)
	}
	// 3 items over 2 orders, 2 distinct products: one batched call.
	if len(h.shop.productCalls) != 1 || len(h.shop.productCalls[0]) != 2 {
		t.Errorf("product calls = %v, want one batch of 2 IDs", h.shop.productCalls)
	}
	if h.shop.notesCalls != 1 {
		t.Errorf("notifications fetched %d times, want once per response", h.shop.notesCalls)
	}
}

func TestNullsAndErrorCodes(t *testing.T) {
	h := newHarness(t)
	alice := keys.Token("alice")

	resp := h.query(t, alice, `{ order(id: "nope") { id } }`, nil)
	if len(resp.Errors) != 0 || string(resp.Data["order"]) != "null" {
		t.Errorf("missing order: %+v %s, want null without an error", resp.Errors, resp.Data["order"])
	}

	resp = h.query(t, "", `{ orders { id } }`, nil)
	if len(resp.Errors) != 1 || resp.Errors[0].Extensions["code"] != "UNAUTHENTICATED" {
		t.Errorf("anonymous: %+v", resp.Errors)
	}

	h.shop.placeErr = &domain.BackendError{Kind: domain.ErrConflict, Detail: "coupon used up"}
	resp = h.query(t, alice, `mutation($in: PlaceOrderInput!) { placeOrder(input: $in) { id } }`,
		map[string]any{"in": map[string]any{"items": []map[string]any{{"productId": "kb", "quantity": 1}}, "couponCode": "X"}})
	if len(resp.Errors) != 1 || resp.Errors[0].Message != "coupon used up" || resp.Errors[0].Extensions["code"] != "CONFLICT" {
		t.Errorf("conflict: %+v", resp.Errors)
	}

	h.shop.placeErr = errors.New("pq: password authentication failed for user order")
	resp = h.query(t, alice, `mutation { placeOrder(input: {items: [{productId: "kb", quantity: 1}]}) { id } }`, nil)
	if len(resp.Errors) != 1 || resp.Errors[0].Message != "internal error" || resp.Errors[0].Extensions["code"] != "INTERNAL" {
		t.Errorf("internal error leaked or mis-coded: %+v", resp.Errors)
	}

	resp = h.query(t, alice, `{ orders { nope } }`, nil)
	if len(resp.Errors) == 0 || resp.Errors[0].Extensions["code"] != "GRAPHQL_VALIDATION_FAILED" {
		t.Errorf("validation: %+v", resp.Errors)
	}
}

func TestLimits(t *testing.T) {
	h := newHarness(t, func(c *graphql.ServerConfig) { c.ComplexityLimit = 5; c.Introspection = false })
	resp := h.query(t, keys.Token("alice"), `{ orders { id status items { name product { id name stock } } } }`, nil)
	if len(resp.Errors) == 0 || !strings.Contains(resp.Errors[0].Message, "complexity") {
		t.Errorf("over the complexity limit: %+v", resp.Errors)
	}
	resp = h.query(t, "", `{ __schema { types { name } } }`, nil)
	if len(resp.Errors) == 0 {
		t.Error("introspection answered while disabled")
	}
}

// ---- subscriptions --------------------------------------------------------------

type wsMsg struct {
	ID      string          `json:"id,omitempty"`
	Type    string          `json:"type"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

func dial(t *testing.T, h *harness, initPayload any) *coderws.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	conn, _, err := coderws.Dial(ctx, "ws"+strings.TrimPrefix(h.srv.URL, "http"),
		&coderws.DialOptions{Subprotocols: []string{"graphql-transport-ws"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.CloseNow() })
	if err := wsjson.Write(ctx, conn, map[string]any{"type": "connection_init", "payload": initPayload}); err != nil {
		t.Fatal(err)
	}
	return conn
}

func read(t *testing.T, conn *coderws.Conn) wsMsg {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for {
		var m wsMsg
		if err := wsjson.Read(ctx, conn, &m); err != nil {
			t.Fatalf("read: %v", err)
		}
		if m.Type != "ping" && m.Type != "pong" && m.Type != "ka" {
			return m
		}
	}
}

func statusOf(t *testing.T, m wsMsg) string {
	t.Helper()
	var p struct {
		Data struct {
			OrderUpdated struct {
				Status  string
				Payment *struct{ Status string }
			}
		}
		Errors []struct{ Message string }
	}
	if err := json.Unmarshal(m.Payload, &p); err != nil || m.Type != "next" {
		t.Fatalf("message %s %s: %v", m.Type, m.Payload, err)
	}
	return p.Data.OrderUpdated.Status
}

func TestSubscription_OverWebSocket(t *testing.T) {
	h := newHarness(t)
	conn := dial(t, h, map[string]string{"Authorization": "Bearer " + keys.Token("alice")})
	if m := read(t, conn); m.Type != "connection_ack" {
		t.Fatalf("got %s, want connection_ack", m.Type)
	}
	_ = wsjson.Write(t.Context(), conn, map[string]any{"id": "1", "type": "subscribe",
		"payload": map[string]any{"query": `subscription { orderUpdated(id: "o1") { status payment { status } } }`}})

	if s := statusOf(t, read(t, conn)); s != "PENDING" {
		t.Fatalf("first = %s, want the current state", s)
	}
	h.shop.set("o1", domain.OrderAwaitingPayment)
	h.hub.Notify("o1")
	if s := statusOf(t, read(t, conn)); s != "AWAITING_PAYMENT" {
		t.Fatalf("after an event = %s", s)
	}

	// Unsubscribing stops the watch.
	_ = wsjson.Write(t.Context(), conn, map[string]any{"id": "1", "type": "complete"})
	deadline := time.Now().Add(2 * time.Second)
	for h.hub.Watching() != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := h.hub.Watching(); n != 0 {
		t.Errorf("still watching %d orders after complete", n)
	}
}

func TestSubscription_RefusesBadTokensAndOthersOrders(t *testing.T) {
	h := newHarness(t)
	conn := dial(t, h, map[string]string{"Authorization": "Bearer " + authtest.New().Token("alice")})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var m wsMsg
	if err := wsjson.Read(ctx, conn, &m); err == nil || coderws.CloseStatus(err) == -1 {
		t.Errorf("forged token: got %+v / %v, want the connection closed without an ack", m, err)
	}

	conn = dial(t, h, map[string]string{"Authorization": "Bearer " + keys.Token("alice")})
	read(t, conn) // ack
	_ = wsjson.Write(t.Context(), conn, map[string]any{"id": "1", "type": "subscribe",
		"payload": map[string]any{"query": `subscription { orderUpdated(id: "not-hers") { status } }`}})
	if m := read(t, conn); !strings.Contains(string(m.Payload), `"code":"NOT_FOUND"`) || strings.Contains(string(m.Payload), `"status"`) {
		t.Errorf("someone else's order: %s %s", m.Type, m.Payload)
	}
}

func TestSubscription_OverSSE(t *testing.T) {
	h := newHarness(t)
	body := `{"query":"subscription { orderUpdated(id: \"o1\") { status } }"}`
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, h.srv.URL, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Authorization", "Bearer "+keys.Token("alice"))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	lines := bufio.NewScanner(resp.Body)
	next := func() string {
		for lines.Scan() {
			if data, ok := strings.CutPrefix(lines.Text(), "data: "); ok {
				return data
			}
		}
		t.Fatalf("stream ended: %v", lines.Err())
		return ""
	}
	if d := next(); !strings.Contains(d, `"PENDING"`) {
		t.Fatalf("first event %s", d)
	}
	h.shop.set("o1", domain.OrderCancelled)
	h.hub.Notify("o1")
	if d := next(); !strings.Contains(d, `"CANCELLED"`) {
		t.Fatalf("second event %s", d)
	}
}
