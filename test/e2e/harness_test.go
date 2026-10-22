// Package e2e runs every service and the gateway in-process, wired exactly
// as in production: real TCP gRPC between services, a real NATS JetStream
// server (embedded) between them, real signed tokens, and real HTTP in
// front. Tests named *_Postgres also use real databases; they
// run when TEST_DATABASE_URL is set (make test-integration).
package e2e

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"go.opentelemetry.io/otel"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"google.golang.org/grpc"

	cartapp "github.com/drew/microservice/internal/cart/app"
	customerapp "github.com/drew/microservice/internal/customer/app"
	"github.com/drew/microservice/internal/gateway/adapter/shopclient"
	gatewayapp "github.com/drew/microservice/internal/gateway/app"
	gatewayconfig "github.com/drew/microservice/internal/gateway/config"
	gatewayservice "github.com/drew/microservice/internal/gateway/core/service"
	inventoryapp "github.com/drew/microservice/internal/inventory/app"
	"github.com/drew/microservice/internal/inventory/core/domain"
	notificationapp "github.com/drew/microservice/internal/notification/app"
	orderapp "github.com/drew/microservice/internal/order/app"
	"github.com/drew/microservice/internal/payment/adapter/provider"
	paymentapp "github.com/drew/microservice/internal/payment/app"
	"github.com/drew/microservice/internal/pkg/auth/authtest"
	envvars "github.com/drew/microservice/internal/pkg/env"
	"github.com/drew/microservice/internal/pkg/grpcx"
	"github.com/drew/microservice/internal/pkg/lifecycle"
	"github.com/drew/microservice/internal/pkg/natsx"
	"github.com/drew/microservice/internal/pkg/natsx/natstest"
	"github.com/drew/microservice/internal/pkg/postgres"
	"github.com/drew/microservice/internal/pkg/postgres/pgtest"
	"github.com/drew/microservice/internal/pkg/telemetry"
	shippingapp "github.com/drew/microservice/internal/shipping/app"
)

type env struct {
	orderURL, inventoryURL, notificationURL, customerURL, paymentURL, shippingURL, cartURL string
	gatewayURL                                                                             string
	cards                                                                                  *provider.Fake
	spans                                                                                  *tracetest.SpanRecorder
	keys                                                                                   *authtest.Keys
	nats                                                                                   *natstest.Server
	stopInv, stopCustomer                                                                  func()
	profiles                                                                               map[string]bool
}

// setup chooses what a test environment shares with others. Zero values
// mean in-memory storage, a fresh NATS server and fresh keys.
type setup struct {
	ordersDB, inventoryDB, notificationsDB, customersDB, paymentsDB, shipmentsDB, cartsDB string // Postgres URLs
	// cartTTL is how long an idle cart lives (default: a day).
	cartTTL time.Duration
	// shippingStep is the simulated courier step. The default (1s) leaves
	// time to cancel a confirmed order before it ships.
	shippingStep time.Duration
	nats         *natstest.Server
	keys         *authtest.Keys
	// gatewayRate limits requests per second per caller at the gateway
	// (default: unlimited, so polling tests aren't throttled).
	gatewayRate float64
}

// postgresSetup gives each service its own fresh schema.
func postgresSetup(t *testing.T) setup {
	return setup{
		ordersDB: pgtest.URL(t), inventoryDB: pgtest.URL(t), notificationsDB: pgtest.URL(t),
		customersDB: pgtest.URL(t), paymentsDB: pgtest.URL(t), shipmentsDB: pgtest.URL(t), cartsDB: pgtest.URL(t),
	}
}

func start(t *testing.T) *env { return startWith(t, setup{}) }

func startWith(t *testing.T, s setup) *env {
	t.Helper()
	otel.SetTextMapPropagator(propagation.TraceContext{})
	if s.nats == nil {
		s.nats = natstest.Start(t)
	}
	if s.keys == nil {
		s.keys = authtest.New()
	}

	spans := tracetest.NewSpanRecorder()
	tel := &telemetry.Telemetry{
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		TracerProvider: sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans)),
		MeterProvider:  metricnoop.NewMeterProvider(),
	}
	ctx := context.Background()
	openDB := func(url string) *sql.DB {
		if url == "" {
			return nil
		}
		db, err := postgres.Open(ctx, url, postgres.Telemetry{TracerProvider: tel.TracerProvider, MeterProvider: tel.MeterProvider})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		return db
	}
	// Each service gets its own NATS connection, as in production.
	connect := func(name string) natsx.Config { return natsx.Config{URL: s.nats.URL(), Name: name} }
	js := func(name string) jetstream.JetStream {
		nc, js, err := natsx.Connect(connect(name), tel.Logger)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(nc.Close)
		return js
	}

	// Inventory: gRPC on a random loopback port, REST via httptest, consumer.
	seed := []domain.Product{
		{ID: "kb", Name: "Keyboard", PriceCents: 10000, Stock: 3, LowStockThreshold: 2},
		{ID: "mouse", Name: "Mouse", PriceCents: 2500, Stock: 10},
	}
	inv, err := inventoryapp.New(ctx, "inventory", inventoryapp.Deps{
		Telemetry: tel, DB: openDB(s.inventoryDB), Seed: seed, JetStream: js("inventory"), Auth: s.keys.Verifier,
	})
	if err != nil {
		t.Fatal(err)
	}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = inv.GRPCServer.Serve(lis) }()
	t.Cleanup(inv.GRPCServer.Stop)
	invHTTP := httptest.NewServer(inv.HTTPHandler)
	t.Cleanup(invHTTP.Close)
	runWorkers(t, inv.Workers)

	// Customer: gRPC on a random loopback port + REST.
	cust, err := customerapp.New(ctx, "customer", customerapp.Deps{
		Telemetry: tel, DB: openDB(s.customersDB), Auth: s.keys.Verifier,
	})
	if err != nil {
		t.Fatal(err)
	}
	custLis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = cust.GRPCServer.Serve(custLis) }()
	t.Cleanup(cust.GRPCServer.Stop)
	custHTTP := httptest.NewServer(cust.HTTPHandler)
	t.Cleanup(custHTTP.Close)

	// Order: dials inventory and customer over real TCP, relays its outbox to NATS.
	dial := func(addr string, opts ...grpc.DialOption) *grpc.ClientConn {
		conn, err := grpcx.Dial(addr, grpcx.Telemetry{
			Logger: tel.Logger, TracerProvider: tel.TracerProvider, MeterProvider: tel.MeterProvider,
		}, opts...)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		return conn
	}
	conn := dial(lis.Addr().String())
	ord, err := orderapp.New(ctx, "order", orderapp.Deps{
		Telemetry: tel, DB: openDB(s.ordersDB), Inventory: conn, InventoryTimeout: 2 * time.Second,
		Customer: dial(custLis.Addr().String()), CustomerTimeout: 2 * time.Second,
		JetStream: js("order"), Auth: s.keys.Verifier,
	})
	if err != nil {
		t.Fatal(err)
	}
	orderHTTP := httptest.NewServer(ord.HTTPHandler)
	t.Cleanup(orderHTTP.Close)
	orderLis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = ord.GRPCServer.Serve(orderLis) }()
	t.Cleanup(ord.GRPCServer.Stop)
	runWorkers(t, ord.Workers)

	// Cart: prices from inventory, checkout through order's gRPC API as the
	// shopper (token relay).
	if s.cartTTL == 0 {
		s.cartTTL = 24 * time.Hour
	}
	cart, err := cartapp.New(ctx, "cart", cartapp.Deps{
		Telemetry: tel, DB: openDB(s.cartsDB), JetStream: js("cart"), Auth: s.keys.Verifier,
		Inventory: dial(lis.Addr().String()), Orders: dial(orderLis.Addr().String(), grpcx.TokenRelay()),
		CallTimeout: 2 * time.Second, OrdersURL: orderHTTP.URL,
		TTL: s.cartTTL, ExpiryInterval: min(s.cartTTL/4, time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}
	cartHTTP := httptest.NewServer(cart.HTTPHandler)
	t.Cleanup(cartHTTP.Close)
	runWorkers(t, cart.Workers)

	// Payment: the fake card processor declines anything over $250.
	cards := &provider.Fake{DeclineOverCents: 25000}
	pay, err := paymentapp.New(ctx, "payment", paymentapp.Deps{
		Telemetry: tel, DB: openDB(s.paymentsDB), JetStream: js("payment"), Auth: s.keys.Verifier, Provider: cards,
	})
	if err != nil {
		t.Fatal(err)
	}
	payHTTP := httptest.NewServer(pay.HTTPHandler)
	t.Cleanup(payHTTP.Close)
	runWorkers(t, pay.Workers)

	// Shipping: saga workers + the courier simulator.
	if s.shippingStep == 0 {
		s.shippingStep = time.Second
	}
	ship, err := shippingapp.New(ctx, "shipping", shippingapp.Deps{
		Telemetry: tel, DB: openDB(s.shipmentsDB), JetStream: js("shipping"), Auth: s.keys.Verifier, StepDelay: s.shippingStep,
	})
	if err != nil {
		t.Fatal(err)
	}
	shipHTTP := httptest.NewServer(ship.HTTPHandler)
	t.Cleanup(shipHTTP.Close)
	runWorkers(t, ship.Workers)

	// Notification: consumer workers + read API.
	notif, err := notificationapp.New(ctx, "notification", notificationapp.Deps{
		Telemetry: tel, DB: openDB(s.notificationsDB), JetStream: js("notification"), Auth: s.keys.Verifier,
		Customers: dial(custLis.Addr().String()), CustomerTimeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	notifHTTP := httptest.NewServer(notif.HTTPHandler)
	t.Cleanup(notifHTTP.Close)
	runWorkers(t, notif.Workers)

	// Gateway: the public entry point over all of the above, with its own
	// NATS connection for live subscriptions.
	gwCfg, err := gatewayconfig.Load(envvars.Map(nil))
	if err != nil {
		t.Fatal(err)
	}
	gwCfg.Upstreams = shopclient.URLs{
		Order: orderHTTP.URL, Inventory: invHTTP.URL, Cart: cartHTTP.URL, Customer: custHTTP.URL,
		Payment: payHTTP.URL, Shipping: shipHTTP.URL, Notification: notifHTTP.URL,
	}
	gwCfg.RateLimit, gwCfg.RateBurst = s.gatewayRate, 2
	gwCfg.Watch = gatewayservice.WatchConfig{Settle: 50 * time.Millisecond, Resync: time.Second, MaxDuration: time.Minute}
	gwNATS, _, err := natsx.Connect(connect("gateway"), tel.Logger)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(gwNATS.Close)
	gw, err := gatewayapp.New(gwCfg, gatewayapp.Deps{
		Telemetry: tel, Auth: s.keys.Verifier, Inventory: dial(lis.Addr().String()), NATS: gwNATS,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = gw.Close() })
	gwHTTP := httptest.NewServer(gw.HTTPHandler)
	t.Cleanup(gwHTTP.Close)

	return &env{
		gatewayURL: gwHTTP.URL,
		orderURL:   orderHTTP.URL, inventoryURL: invHTTP.URL, notificationURL: notifHTTP.URL, customerURL: custHTTP.URL,
		paymentURL: payHTTP.URL, cards: cards, shippingURL: shipHTTP.URL, cartURL: cartHTTP.URL,
		spans: spans, keys: s.keys, nats: s.nats, stopInv: inv.GRPCServer.Stop, stopCustomer: cust.GRPCServer.Stop,
		profiles: map[string]bool{},
	}
}

func runWorkers(t *testing.T, workers []lifecycle.Server) {
	t.Helper()
	if len(workers) == 0 {
		t.Fatal("expected background workers")
	}
	for _, w := range workers {
		go func() { _ = w.Serve() }()
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = w.Shutdown(ctx)
		})
	}
}

// call sends a JSON request; token is a bearer token or "".
func call(t *testing.T, method, url, token, body string, out any) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, url, bytes.NewBufferString(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if out != nil {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			t.Fatalf("%s %s: decode: %v", method, url, err)
		}
	}
	return resp
}

// eventually polls cond: event-driven effects are asynchronous.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

type order struct {
	ID            string `json:"id"`
	CustomerID    string `json:"customer_id"`
	Status        string `json:"status"`
	FailureReason string `json:"failure_reason"`
	TotalCents    int64  `json:"total_cents"`
	DiscountCents int64  `json:"discount_cents"`
}

type notification struct {
	Kind    string `json:"kind"`
	OrderID string `json:"order_id"`
	Message string `json:"message"`
}

func (e *env) stockOf(t *testing.T, id string) int {
	t.Helper()
	var p struct {
		Stock int `json:"stock"`
	}
	call(t, http.MethodGet, e.inventoryURL+"/v1/products/"+id, "", "", &p)
	return p.Stock
}

// payment reads an order's payment status as its customer.
func (e *env) payment(t *testing.T, customer, orderID string) string {
	t.Helper()
	var p struct {
		Status string `json:"status"`
	}
	call(t, http.MethodGet, e.paymentURL+"/v1/payments?order_id="+orderID, e.keys.Token(customer), "", &p)
	return p.Status
}

type shipment struct {
	Status         string `json:"status"`
	TrackingNumber string `json:"tracking_number"`
}

func (e *env) shipment(t *testing.T, customer, orderID string) shipment {
	t.Helper()
	var s shipment
	call(t, http.MethodGet, e.shippingURL+"/v1/shipments?order_id="+orderID, e.keys.Token(customer), "", &s)
	return s
}

func (e *env) notifications(t *testing.T, customer string) []notification {
	t.Helper()
	var body struct {
		Notifications []notification `json:"notifications"`
	}
	call(t, http.MethodGet, e.notificationURL+"/v1/notifications", e.keys.Token(customer), "", &body)
	return body.Notifications
}

// ensureProfile gives customer a profile with a shipping address (once).
func (e *env) ensureProfile(t *testing.T, customer string) {
	t.Helper()
	if e.profiles[customer] {
		return
	}
	body := `{"name":"` + customer + `","email":"` + customer + `@example.com",
		"shipping_address":{"name":"` + customer + `","line1":"1 Main St","city":"Berlin","postal_code":"10115","country":"DE"}}`
	if resp := call(t, http.MethodPut, e.customerURL+"/v1/customers/me", e.keys.Token(customer), body, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("create profile for %s: status %d", customer, resp.StatusCode)
	}
	e.profiles[customer] = true
}

func (e *env) placeOrder(t *testing.T, customer, items string) order {
	t.Helper()
	e.ensureProfile(t, customer)
	return e.placeOrderBody(t, customer, `{"items":`+items+`}`)
}

func (e *env) placeOrderBody(t *testing.T, customer, body string) order {
	t.Helper()
	e.ensureProfile(t, customer)
	var o order
	if resp := call(t, http.MethodPost, e.orderURL+"/v1/orders", e.keys.Token(customer), body, &o); resp.StatusCode != http.StatusAccepted {
		t.Fatalf("create status = %d, want 202", resp.StatusCode)
	}
	if o.Status != "PENDING" {
		t.Fatalf("new order is %s, want PENDING", o.Status)
	}
	return o
}

// getOrder reads an order as its customer.
func (e *env) getOrder(t *testing.T, customer, id string) order {
	t.Helper()
	var o order
	call(t, http.MethodGet, e.orderURL+"/v1/orders/"+id, e.keys.Token(customer), "", &o)
	return o
}

// waitStatus polls until the saga has moved the order to status.
func (e *env) waitStatus(t *testing.T, customer, id, status string) order {
	t.Helper()
	var o order
	eventually(t, "order "+id+" to become "+status, func() bool {
		o = e.getOrder(t, customer, id)
		return o.Status == status
	})
	return o
}
