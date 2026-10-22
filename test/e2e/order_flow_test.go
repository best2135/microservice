package e2e

import (
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

func TestOrderLifecycle(t *testing.T)          { testOrderLifecycle(t, start(t)) }
func TestOrderLifecycle_Postgres(t *testing.T) { testOrderLifecycle(t, startWith(t, postgresSetup(t))) }

// testOrderLifecycle follows the saga: placed, stock reserved, paid,
// confirmed; then a failed placement and a cancellation with refund.
func testOrderLifecycle(t *testing.T, e *env) {
	alice := e.keys.Token("alice")

	// 1. Placing answers at once with PENDING; inventory reserves the stock
	// when it consumes orders.placed, and order moves on when it hears back.
	created := e.placeOrder(t, "alice", `[{"product_id":"kb","quantity":2},{"product_id":"mouse","quantity":1}]`)
	if created.TotalCents != 22500 || created.CustomerID != "alice" {
		t.Fatalf("created = %+v", created)
	}
	e.waitStatus(t, "alice", created.ID, "CONFIRMED")
	if got := e.stockOf(t, "kb"); got != 1 {
		t.Fatalf("kb stock after reservation = %d, want 1", got)
	}
	if got := e.payment(t, "alice", created.ID); got != "CHARGED" || !e.cards.Charged(created.ID) {
		t.Fatalf("payment = %s, card charged = %v", got, e.cards.Charged(created.ID))
	}

	// 2. Oversell: accepted (pricing works), then FAILED by inventory, which
	// takes nothing (all-or-nothing).
	oversold := e.placeOrder(t, "alice", `[{"product_id":"mouse","quantity":1},{"product_id":"kb","quantity":5}]`)
	failed := e.waitStatus(t, "alice", oversold.ID, "FAILED")
	if failed.FailureReason != "out_of_stock" {
		t.Fatalf("failure reason = %q", failed.FailureReason)
	}
	if got := e.stockOf(t, "mouse"); got != 9 {
		t.Fatalf("mouse stock after rejected order = %d, want 9", got)
	}

	// 3. Unknown product is still refused synchronously (pricing fails).
	if resp := call(t, http.MethodPost, e.orderURL+"/v1/orders", alice,
		`{"items":[{"product_id":"ghost","quantity":1}]}`, nil); resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("unknown product status = %d, want 422", resp.StatusCode)
	}

	// 4. Cancel a confirmed (paid) order: inventory releases the stock and
	// payment refunds, each reacting to orders.cancelled.
	var cancelled order
	if resp := call(t, http.MethodPost, e.orderURL+"/v1/orders/"+created.ID+"/cancel", alice, "", &cancelled); resp.StatusCode != http.StatusOK || cancelled.Status != "CANCELLED" {
		t.Fatalf("cancel = %d %+v", resp.StatusCode, cancelled)
	}
	eventually(t, "stock released by the event consumer", func() bool { return e.stockOf(t, "kb") == 3 })
	eventually(t, "payment refunded", func() bool { return e.payment(t, "alice", created.ID) == "REFUNDED" })
	eventually(t, "shipment stopped", func() bool { return e.shipment(t, "alice", created.ID).Status == "CANCELLED" })
	if !e.cards.Refunded(created.ID) {
		t.Fatal("card not refunded")
	}
	if resp := call(t, http.MethodPost, e.orderURL+"/v1/orders/"+created.ID+"/cancel", alice, "", nil); resp.StatusCode != http.StatusConflict {
		t.Fatalf("second cancel status = %d, want 409", resp.StatusCode)
	}
	if got := e.stockOf(t, "kb"); got != 3 {
		t.Fatalf("kb stock = %d after everything settled, want 3 (released exactly once)", got)
	}
}

// TestDelivered runs the whole happy path, courier included, then checks the
// one rule the parcel imposes: once it has shipped, it can't be cancelled.
func TestDelivered(t *testing.T) {
	e := startWith(t, setup{shippingStep: 100 * time.Millisecond})
	o := e.placeOrder(t, "alice", `[{"product_id":"mouse","quantity":1}]`)
	for _, status := range []string{"CONFIRMED", "SHIPPED", "DELIVERED"} {
		e.waitStatus(t, "alice", o.ID, status)
	}
	if s := e.shipment(t, "alice", o.ID); s.Status != "DELIVERED" || s.TrackingNumber == "" {
		t.Fatalf("shipment = %+v", s)
	}
	if resp := call(t, http.MethodPost, e.orderURL+"/v1/orders/"+o.ID+"/cancel", e.keys.Token("alice"), "", nil); resp.StatusCode != http.StatusConflict {
		t.Fatalf("cancel after delivery = %d, want 409", resp.StatusCode)
	}
	// The courier works on a timer, yet its events join the order's trace:
	// one trace from the customer's click to the parcel at the door.
	eventually(t, "delivery in the placement trace", func() bool {
		root, _ := findRoot(t, e, "POST /v1/orders")
		got := spanNames(e, root.SpanContext().TraceID())
		return slices.Contains(got, "publish shipments.shipped") && slices.Contains(got, "publish shipments.delivered") &&
			slices.Contains(got, "process shipments.delivered/order")
	})
}

// TestPaymentDeclined: the saga's compensation. The card is declined after
// stock was reserved, so inventory puts the stock back (it listens to
// payments.failed) and the order fails.
func TestPaymentDeclined(t *testing.T) {
	e := start(t)
	o := e.placeOrder(t, "alice", `[{"product_id":"kb","quantity":3}]`) // $300: over the fake's $250 limit
	failed := e.waitStatus(t, "alice", o.ID, "FAILED")
	if failed.FailureReason != "payment_declined" {
		t.Fatalf("failure reason = %q", failed.FailureReason)
	}
	if got := e.payment(t, "alice", o.ID); got != "DECLINED" {
		t.Fatalf("payment = %s", got)
	}
	eventually(t, "stock released by compensation", func() bool { return e.stockOf(t, "kb") == 3 })
}

// TestCancelBeforeReservation: the cancel can reach inventory before the
// order it cancels. The tombstone stops the late orders.placed from taking
// stock that nobody would ever give back.
func TestCancelBeforeReservation(t *testing.T) {
	e := start(t)
	for range 20 {
		o := e.placeOrder(t, "alice", `[{"product_id":"mouse","quantity":1}]`)
		if resp := call(t, http.MethodPost, e.orderURL+"/v1/orders/"+o.ID+"/cancel", e.keys.Token("alice"), "", nil); resp.StatusCode != http.StatusOK {
			t.Fatalf("cancel = %d", resp.StatusCode)
		}
	}
	// Whatever the interleaving, every unit comes back.
	eventually(t, "all stock back", func() bool { return e.stockOf(t, "mouse") == 10 })
}

func TestCoupons(t *testing.T) {
	e := start(t)
	admin := e.keys.Token("ops", "admin")
	if resp := call(t, http.MethodPost, e.orderURL+"/v1/coupons", e.keys.Token("alice"),
		`{"code":"ONCE","percent_off":10,"expires_at":"2099-01-01T00:00:00Z","max_redemptions":1}`, nil); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("customer creates coupon = %d, want 403", resp.StatusCode)
	}
	if resp := call(t, http.MethodPost, e.orderURL+"/v1/coupons", admin,
		`{"code":"ONCE","percent_off":10,"expires_at":"2099-01-01T00:00:00Z","max_redemptions":1}`, nil); resp.StatusCode != http.StatusCreated {
		t.Fatalf("admin creates coupon = %d", resp.StatusCode)
	}

	withCoupon := `{"items":[{"product_id":"mouse","quantity":2}],"coupon_code":"once"}`
	first := e.placeOrderBody(t, "alice", withCoupon)
	if first.DiscountCents != 500 || first.TotalCents != 4500 {
		t.Fatalf("discounted order = %+v", first)
	}
	e.ensureProfile(t, "bob")
	if resp := call(t, http.MethodPost, e.orderURL+"/v1/orders", e.keys.Token("bob"), withCoupon, nil); resp.StatusCode != http.StatusConflict {
		t.Fatalf("used-up coupon = %d, want 409", resp.StatusCode)
	}
	// Cancelling gives the redemption back.
	call(t, http.MethodPost, e.orderURL+"/v1/orders/"+first.ID+"/cancel", e.keys.Token("alice"), "", nil)
	e.placeOrderBody(t, "bob", withCoupon)
}

// TestDistributedTrace proves trace context crosses the HTTP -> gRPC boundary.
func TestDistributedTrace(t *testing.T) {
	e := start(t)
	e.placeOrder(t, "alice", `[{"product_id":"kb","quantity":1}]`)

	root, byName := findRoot(t, e, "POST /v1/orders")
	if root.SpanKind() != trace.SpanKindServer {
		t.Errorf("root span kind = %v", root.SpanKind())
	}
	traceID := root.SpanContext().TraceID()
	for _, name := range []string{"OrderService.CreateOrder", "inventory.v1.InventoryService/GetProducts", "customer.v1.CustomerService/GetCustomer"} {
		spans := byName[name]
		if len(spans) == 0 {
			t.Errorf("missing span %q; got %v", name, keys(byName))
			continue
		}
		for _, s := range spans {
			if s.SpanContext().TraceID() != traceID {
				t.Errorf("span %q (%v) has trace %s, want %s", name, s.SpanKind(), s.SpanContext().TraceID(), traceID)
			}
		}
	}
	if n := len(byName["inventory.v1.InventoryService/GetProducts"]); n != 2 {
		t.Errorf("GetProducts spans = %d, want client+server", n)
	}
}

// TestSagaIsOneTrace follows placement through the broker and back: order
// publishes orders.placed, inventory reserves and publishes stock_reserved,
// order applies it. All one trace, across processes and a message hop each way.
func TestSagaIsOneTrace(t *testing.T) {
	e := start(t)
	o := e.placeOrder(t, "alice", `[{"product_id":"kb","quantity":1}]`)
	e.waitStatus(t, "alice", o.ID, "CONFIRMED")

	want := []string{
		"publish orders.placed", "process orders.placed/inventory", "process orders.placed/payment",
		"publish inventory.stock_reserved", "process inventory.stock_reserved/order", "process inventory.stock_reserved/payment",
		"payment_provider.charge", "publish payments.succeeded", "process payments.succeeded/order",
		"process payments.succeeded/shipping",
		"OrderService.HandleSagaEvent", "publish orders.confirmed",
	}
	eventually(t, "the whole saga in one trace", func() bool {
		root, _ := findRoot(t, e, "POST /v1/orders")
		got := spanNames(e, root.SpanContext().TraceID())
		for _, w := range want {
			if !slices.Contains(got, w) {
				return false
			}
		}
		return true
	})
}

// TestTraceCrossesTheBroker follows a cancel through the outbox, NATS and
// both consumers.
func TestTraceCrossesTheBroker(t *testing.T) {
	e := start(t)
	o := e.placeOrder(t, "alice", `[{"product_id":"kb","quantity":1}]`)
	call(t, http.MethodPost, e.orderURL+"/v1/orders/"+o.ID+"/cancel", e.keys.Token("alice"), "", nil)

	eventually(t, "producer and consumer spans", func() bool {
		root, _ := findRoot(t, e, "POST /v1/orders/{id}/cancel")
		got := spanNames(e, root.SpanContext().TraceID())
		return slices.Contains(got, "publish orders.cancelled") &&
			slices.Contains(got, "process orders.cancelled/inventory") &&
			slices.Contains(got, "process orders.cancelled/notification")
	})
}

// TestShippingAddressComesFromCustomer: order asks the customer service over
// gRPC and refuses to sell to someone it couldn't ship to.
func TestShippingAddressComesFromCustomer(t *testing.T) {
	e := start(t)
	items := `{"items":[{"product_id":"kb","quantity":1}]}`
	if resp := call(t, http.MethodPost, e.orderURL+"/v1/orders", e.keys.Token("no-profile"), items, nil); resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("no profile: status %d, want 422", resp.StatusCode)
	}

	var o struct {
		ShippingAddress struct{ City string } `json:"shipping_address"`
	}
	e.ensureProfile(t, "alice")
	call(t, http.MethodPost, e.orderURL+"/v1/orders", e.keys.Token("alice"), items, &o)
	if o.ShippingAddress.City != "Berlin" {
		t.Fatalf("order address = %+v, want the profile's", o.ShippingAddress)
	}

	e.stopCustomer()
	if resp := call(t, http.MethodPost, e.orderURL+"/v1/orders", e.keys.Token("alice"), items, nil); resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("customer down: status %d, want 503", resp.StatusCode)
	}
}

func TestInventoryDown(t *testing.T) {
	e := start(t)
	alice := e.keys.Token("alice")
	o := e.placeOrder(t, "alice", `[{"product_id":"kb","quantity":1}]`)
	e.waitStatus(t, "alice", o.ID, "CONFIRMED")
	e.stopInv()

	// Pricing needs inventory's gRPC API...
	if resp := call(t, http.MethodPost, e.orderURL+"/v1/orders", alice, `{"items":[{"product_id":"kb","quantity":1}]}`, nil); resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("create status = %d, want 503", resp.StatusCode)
	}
	// ...cancelling doesn't: it only writes an event.
	if resp := call(t, http.MethodPost, e.orderURL+"/v1/orders/"+o.ID+"/cancel", alice, "", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("cancel status = %d, want 200 while inventory's gRPC API is down", resp.StatusCode)
	}
	if resp := call(t, http.MethodGet, e.orderURL+"/readyz", "", "", nil); resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("readyz = %d, want 503", resp.StatusCode)
	}
	if resp := call(t, http.MethodGet, e.orderURL+"/healthz", "", "", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("healthz = %d, want 200 (liveness must not depend on inventory)", resp.StatusCode)
	}
}

// TestOutboxBuffersWhileNATSDown: with the broker down, orders are still
// accepted and cancelled. Their events wait in the outbox and the saga
// continues as soon as NATS is back.
func TestOutboxBuffersWhileNATSDown(t *testing.T) {
	e := start(t)
	alice := e.keys.Token("alice")
	o := e.placeOrder(t, "alice", `[{"product_id":"kb","quantity":2}]`)
	e.waitStatus(t, "alice", o.ID, "CONFIRMED")

	e.nats.Stop()
	late := e.placeOrder(t, "alice", `[{"product_id":"mouse","quantity":1}]`)
	if resp := call(t, http.MethodPost, e.orderURL+"/v1/orders/"+o.ID+"/cancel", alice, "", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("cancel with NATS down = %d, want 200", resp.StatusCode)
	}
	if resp := call(t, http.MethodGet, e.orderURL+"/readyz", "", "", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("order readyz = %d, want 200: a broker outage must not take the API down", resp.StatusCode)
	}
	if got := e.stockOf(t, "kb"); got != 1 {
		t.Fatalf("stock = %d, want 1 (the release is waiting in the outbox)", got)
	}

	e.nats.Restart()
	eventually(t, "stock released after NATS returns", func() bool { return e.stockOf(t, "kb") == 3 })
	e.waitStatus(t, "alice", late.ID, "CONFIRMED")
	eventually(t, "refund after NATS returns", func() bool { return e.payment(t, "alice", o.ID) == "REFUNDED" })
}

func TestAuthorization(t *testing.T) {
	e := start(t)
	alice, bob, admin := e.keys.Token("alice"), e.keys.Token("bob"), e.keys.Token("ops", "admin")
	o := e.placeOrder(t, "alice", `[{"product_id":"mouse","quantity":1}]`)
	orderURL := e.orderURL + "/v1/orders/" + o.ID

	tests := []struct {
		name, method, url, token, body string
		want                           int
	}{
		{"no token", http.MethodGet, orderURL, "", "", http.StatusUnauthorized},
		{"forged token", http.MethodGet, orderURL, "eyJhbGciOiJub25lIn0.e30.", "", http.StatusUnauthorized},
		{"owner reads", http.MethodGet, orderURL, alice, "", http.StatusOK},
		{"stranger reads: looks missing", http.MethodGet, orderURL, bob, "", http.StatusNotFound},
		{"stranger cancels: looks missing", http.MethodPost, orderURL + "/cancel", bob, "", http.StatusNotFound},
		{"admin reads", http.MethodGet, orderURL, admin, "", http.StatusOK},
		{"cannot order for someone else", http.MethodPost, e.orderURL + "/v1/orders", bob,
			`{"customer_id":"alice","items":[{"product_id":"kb","quantity":1}]}`, http.StatusBadRequest},
		{"catalogue is public", http.MethodGet, e.inventoryURL + "/v1/products", "", "", http.StatusOK},
		{"customers can't add products", http.MethodPost, e.inventoryURL + "/v1/products", alice,
			`{"name":"Free stuff","price_cents":1,"stock":1}`, http.StatusForbidden},
		{"admins can", http.MethodPost, e.inventoryURL + "/v1/products", admin,
			`{"name":"Desk","price_cents":19900,"stock":1}`, http.StatusCreated},
		{"others' notifications", http.MethodGet, e.notificationURL + "/v1/notifications?customer_id=alice", bob, "", http.StatusForbidden},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if resp := call(t, tt.method, tt.url, tt.token, tt.body, nil); resp.StatusCode != tt.want {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tt.want)
			}
		})
	}
}

// TestRestart_Postgres is the point of a database: orders and stock levels
// survive every service restarting, and re-seeding doesn't refill stock.
func TestRestart_Postgres(t *testing.T) {
	s := postgresSetup(t)
	before := startWith(t, s)
	created := before.placeOrder(t, "alice", `[{"product_id":"kb","quantity":2}]`)
	before.waitStatus(t, "alice", created.ID, "CONFIRMED")

	s.nats, s.keys = before.nats, before.keys
	after := startWith(t, s) // brand-new processes, same databases and broker
	if got := after.getOrder(t, "alice", created.ID); got.ID != created.ID || got.Status != "CONFIRMED" {
		t.Fatalf("order after restart = %+v", got)
	}
	if got := after.stockOf(t, "kb"); got != 1 {
		t.Fatalf("kb stock after restart = %d, want 1", got)
	}
}

// TestDatabaseSpans_Postgres checks that queries join the request's trace.
func TestDatabaseSpans_Postgres(t *testing.T) {
	e := startWith(t, postgresSetup(t))
	e.placeOrder(t, "alice", `[{"product_id":"kb","quantity":1}]`)

	root, _ := findRoot(t, e, "POST /v1/orders")
	var dbSpans int
	for _, s := range e.spans.Ended() {
		if strings.HasPrefix(s.Name(), "sql.") && s.SpanContext().TraceID() == root.SpanContext().TraceID() {
			dbSpans++
		}
	}
	if dbSpans == 0 {
		t.Fatal("no sql spans in the request's trace")
	}
}

// spanNames lists the ended spans of a trace, consumer spans suffixed with
// their consumer group ("process orders.placed/inventory").
func spanNames(e *env, id trace.TraceID) []string {
	var out []string
	for _, s := range e.spans.Ended() {
		if s.SpanContext().TraceID() != id {
			continue
		}
		name := s.Name()
		for _, a := range s.Attributes() {
			if a.Key == "messaging.consumer.group.name" {
				name += "/" + a.Value.AsString()
			}
		}
		out = append(out, name)
	}
	return out
}

// findRoot returns the single server span named route, plus all ended spans
// by name.
func findRoot(t *testing.T, e *env, route string) (sdktrace.ReadOnlySpan, map[string][]sdktrace.ReadOnlySpan) {
	t.Helper()
	var root sdktrace.ReadOnlySpan
	byName := map[string][]sdktrace.ReadOnlySpan{}
	for _, s := range e.spans.Ended() {
		byName[s.Name()] = append(byName[s.Name()], s)
		if s.Name() == route {
			root = s
		}
	}
	if root == nil {
		t.Fatalf("no HTTP server span named %q; got %v", route, keys(byName))
	}
	return root, byName
}

func keys(m map[string][]sdktrace.ReadOnlySpan) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
