package e2e

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	coderws "github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

// gql sends a GraphQL operation to the gateway as customer ("" = anonymous)
// and fails the test on any GraphQL error.
func (e *env) gql(t *testing.T, customer, query string, vars map[string]any, out any) {
	t.Helper()
	if errs := e.gqlErrors(t, customer, query, vars, out); len(errs) > 0 {
		t.Fatalf("graphql errors: %+v", errs)
	}
}

type gqlError struct {
	Message    string         `json:"message"`
	Extensions map[string]any `json:"extensions"`
}

func (e *env) gqlErrors(t *testing.T, customer, query string, vars map[string]any, out any) []gqlError {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"query": query, "variables": vars})
	token := ""
	if customer != "" {
		token = e.keys.Token(customer)
	}
	var resp struct {
		Data   json.RawMessage `json:"data"`
		Errors []gqlError      `json:"errors"`
	}
	if r := call(t, http.MethodPost, e.gatewayURL+"/graphql", token, string(body), &resp); r.StatusCode != http.StatusOK {
		t.Fatalf("graphql status %d", r.StatusCode)
	}
	if out != nil && len(resp.Data) > 0 {
		if err := json.Unmarshal(resp.Data, out); err != nil {
			t.Fatal(err)
		}
	}
	return resp.Errors
}

const profileMutation = `mutation Profile($in: ProfileInput!) { updateProfile(input: $in) { id shippingAddress { city } } }`

func profileVars(name string) map[string]any {
	return map[string]any{"in": map[string]any{"name": name, "email": name + "@example.com",
		"shippingAddress": map[string]any{"name": name, "line1": "1 Main St", "city": "Berlin", "postalCode": "10115", "country": "DE"}}}
}

// TestGateway_CheckoutFollowedLive is the whole shopping trip as a web or
// mobile client makes it: everything through the gateway's GraphQL API,
// the order followed live over a WebSocket until it is delivered.
func TestGateway_CheckoutFollowedLive(t *testing.T) {
	e := start(t)

	var prof struct {
		UpdateProfile struct {
			ID              string
			ShippingAddress struct{ City string }
		}
	}
	e.gql(t, "gwen", profileMutation, profileVars("gwen"), &prof)
	if prof.UpdateProfile.ID != "gwen" || prof.UpdateProfile.ShippingAddress.City != "Berlin" {
		t.Fatalf("profile = %+v", prof)
	}

	var cart struct {
		SetCartItem struct {
			SubtotalCents int
			Items         []struct{ Product struct{ Stock int } }
		}
	}
	e.gql(t, "gwen", `mutation { setCartItem(productId: "mouse", quantity: 2) { subtotalCents items { product { stock } } } }`, nil, &cart)
	if cart.SetCartItem.SubtotalCents != 5000 || cart.SetCartItem.Items[0].Product.Stock != 10 {
		t.Fatalf("cart = %+v", cart)
	}

	var checkout struct {
		Checkout struct {
			ID, Status string
			TotalCents int
		}
	}
	e.gql(t, "gwen", `mutation Checkout { checkout { id status totalCents } }`, nil, &checkout)
	orderID := checkout.Checkout.ID
	if checkout.Checkout.Status != "PENDING" || checkout.Checkout.TotalCents != 5000 {
		t.Fatalf("checkout = %+v", checkout)
	}

	// Follow it live. Browsers can't set headers on a WebSocket, so the
	// token goes in connection_init.
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	conn, _, err := coderws.Dial(ctx, "ws"+strings.TrimPrefix(e.gatewayURL, "http")+"/graphql",
		&coderws.DialOptions{Subprotocols: []string{"graphql-transport-ws"}})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	type msg struct {
		Type    string          `json:"type"`
		Payload json.RawMessage `json:"payload"`
	}
	_ = wsjson.Write(ctx, conn, map[string]any{"type": "connection_init",
		"payload": map[string]string{"Authorization": "Bearer " + e.keys.Token("gwen")}})
	_ = wsjson.Write(ctx, conn, map[string]any{"id": "1", "type": "subscribe", "payload": map[string]any{
		"query":     `subscription Track($id: ID!) { orderUpdated(id: $id) { status payment { status } shipment { status trackingNumber } } }`,
		"variables": map[string]string{"id": orderID},
	}})

	type update struct {
		Status  string
		Payment *struct {
			Status string
		}
		Shipment *struct {
			Status, TrackingNumber string
		}
	}
	var seen []update
	for len(seen) == 0 || seen[len(seen)-1].Status != "DELIVERED" {
		var m msg
		if err := wsjson.Read(ctx, conn, &m); err != nil {
			t.Fatalf("after %+v: %v", seen, err)
		}
		if m.Type != "next" {
			continue // connection_ack, pings
		}
		var p struct {
			Data   struct{ OrderUpdated update }
			Errors []gqlError
		}
		if err := json.Unmarshal(m.Payload, &p); err != nil || len(p.Errors) > 0 {
			t.Fatalf("update %s: %v %+v", m.Payload, err, p.Errors)
		}
		seen = append(seen, p.Data.OrderUpdated)
	}

	// The saga only moves forward, and every stage a customer cares about
	// was pushed as it happened.
	rank := map[string]int{"PENDING": 0, "AWAITING_PAYMENT": 1, "CONFIRMED": 2, "SHIPPED": 3, "DELIVERED": 4}
	var statuses []string
	for i, u := range seen {
		if i > 0 && rank[u.Status] < rank[seen[i-1].Status] {
			t.Fatalf("status went backwards: %+v", seen)
		}
		if len(statuses) == 0 || statuses[len(statuses)-1] != u.Status {
			statuses = append(statuses, u.Status)
		}
	}
	for _, want := range []string{"CONFIRMED", "SHIPPED", "DELIVERED"} {
		if !strings.Contains(strings.Join(statuses, " "), want) {
			t.Errorf("never saw %s live; saw %v", want, statuses)
		}
	}
	last := seen[len(seen)-1]
	if last.Payment == nil || last.Payment.Status != "CHARGED" || last.Shipment == nil ||
		last.Shipment.Status != "DELIVERED" || last.Shipment.TrackingNumber == "" {
		t.Errorf("final update = %+v", last)
	}

	// One query now shows the whole story, assembled from five services.
	var page struct {
		Order struct {
			Status        string
			Items         []struct{ Product struct{ Stock int } }
			Notifications []struct{ Kind string }
		}
	}
	e.gql(t, "gwen", `query($id: ID!) { order(id: $id) { status items { product { stock } } notifications { kind } } }`,
		map[string]any{"id": orderID}, &page)
	if page.Order.Status != "DELIVERED" || page.Order.Items[0].Product.Stock != 8 {
		t.Errorf("order page = %+v", page)
	}
	eventually(t, "delivery notification", func() bool {
		e.gql(t, "gwen", `query($id: ID!) { order(id: $id) { notifications { kind } } }`, map[string]any{"id": orderID}, &page)
		for _, n := range page.Order.Notifications {
			if n.Kind == "order_delivered" {
				return true
			}
		}
		return false
	})

	// And nobody else can see or follow it.
	var other struct{ Order *struct{ ID string } }
	e.gql(t, "mallory", `query($id: ID!) { order(id: $id) { id } }`, map[string]any{"id": orderID}, &other)
	if other.Order != nil {
		t.Errorf("mallory sees gwen's order: %+v", other)
	}
}

// TestGateway_SubscriptionOverSSE follows an order with server-sent events,
// the subscription transport for clients without WebSockets. It runs the
// gateway's whole middleware stack, every layer of which must let flushes
// through.
func TestGateway_SubscriptionOverSSE(t *testing.T) {
	e := start(t)
	o := e.placeOrder(t, "sam", `[{"product_id":"mouse","quantity":1}]`)

	body, _ := json.Marshal(map[string]string{"query": `subscription { orderUpdated(id: "` + o.ID + `") { status } }`})
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, e.gatewayURL+"/graphql", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Authorization", "Bearer "+e.keys.Token("sam"))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("status %d, content-type %q: %s", resp.StatusCode, ct, b)
	}
	lines := bufio.NewScanner(resp.Body)
	for lines.Scan() {
		if strings.HasPrefix(lines.Text(), "data: ") && strings.Contains(lines.Text(), `"CONFIRMED"`) {
			return
		}
	}
	t.Fatalf("stream ended before CONFIRMED: %v", lines.Err())
}

// TestGateway_OneTraceFromGraphQLToTheServices checks that tracing crosses
// the gateway: the GraphQL operation's trace continues into the cart
// service and on to order.
func TestGateway_OneTraceFromGraphQLToTheServices(t *testing.T) {
	e := start(t)
	e.gql(t, "tara", profileMutation, profileVars("tara"), nil)
	e.gql(t, "tara", `mutation { setCartItem(productId: "kb", quantity: 1) { subtotalCents } }`, nil, nil)
	e.gql(t, "tara", `mutation Checkout { checkout { id } }`, nil, nil)

	var traceID string
	for _, s := range e.spans.Ended() {
		if s.Name() == "graphql.mutation Checkout" {
			traceID = s.SpanContext().TraceID().String()
		}
	}
	if traceID == "" {
		t.Fatal("no span for the Checkout operation")
	}
	services := map[string]bool{}
	for _, s := range e.spans.Ended() {
		if s.SpanContext().TraceID().String() == traceID {
			services[s.Name()] = true
		}
	}
	for _, want := range []string{"POST /v1/cart/checkout", "order.v1.OrderService/PlaceOrder", "GET /v1/orders/{id}"} {
		if !services[want] {
			t.Errorf("trace is missing %q; has %v", want, services)
		}
	}
}

// TestGateway_RESTPassThrough checks the REST surface through the proxy.
func TestGateway_RESTPassThrough(t *testing.T) {
	e := start(t)
	g := e.gatewayURL
	tok := e.keys.Token("rex")

	body := `{"name":"rex","email":"rex@example.com","shipping_address":{"name":"rex","line1":"1 St","city":"Oslo","postal_code":"0150","country":"NO"}}`
	if r := call(t, http.MethodPut, g+"/v1/customers/me", tok, body, nil); r.StatusCode != http.StatusOK {
		t.Fatalf("profile through the gateway: %d", r.StatusCode)
	}
	call(t, http.MethodPut, g+"/v1/cart/items/mouse", tok, `{"quantity":1}`, nil)
	r := call(t, http.MethodPost, g+"/v1/cart/checkout", tok, "", nil)
	loc := r.Header.Get("Location")
	if r.StatusCode != http.StatusAccepted || !strings.HasPrefix(loc, "/v1/orders/") {
		t.Fatalf("checkout: %d, Location %q (want a gateway path, not an internal URL)", r.StatusCode, loc)
	}
	var o order
	if r := call(t, http.MethodGet, g+loc, tok, "", &o); r.StatusCode != http.StatusOK || o.CustomerID != "rex" {
		t.Fatalf("following Location: %d %+v", r.StatusCode, o)
	}

	for path, want := range map[string]int{
		"/v1/products":       http.StatusOK,           // public
		"/v1/orders/" + o.ID: http.StatusUnauthorized, // no token: the order service says so
		"/readyz":            http.StatusOK,           // the gateway's own
		"/v1/internal":       http.StatusNotFound,     // not routed anywhere
	} {
		if r := call(t, http.MethodGet, g+path, "", "", nil); r.StatusCode != want {
			t.Errorf("GET %s = %d, want %d", path, r.StatusCode, want)
		}
	}
	// A forged token never reaches a service.
	if r := call(t, http.MethodGet, g+"/v1/products", "not-a-token", "", nil); r.StatusCode != http.StatusUnauthorized {
		t.Errorf("forged token: %d, want 401 at the edge", r.StatusCode)
	}
}

func TestGateway_RateLimit(t *testing.T) {
	e := startWith(t, setup{gatewayRate: 1}) // 1/s, bursts of 2
	tok := e.keys.Token("hasty")
	var codes []int
	for range 3 {
		codes = append(codes, call(t, http.MethodGet, e.gatewayURL+"/v1/products", tok, "", nil).StatusCode)
	}
	if codes[0] != 200 || codes[1] != 200 || codes[2] != http.StatusTooManyRequests {
		t.Fatalf("codes = %v, want 200 200 429", codes)
	}
	// GraphQL shares the budget: same caller, same bucket.
	body, _ := json.Marshal(map[string]string{"query": "{ products { id } }"})
	if r := call(t, http.MethodPost, e.gatewayURL+"/graphql", tok, string(body), nil); r.StatusCode != http.StatusTooManyRequests ||
		r.Header.Get("Retry-After") == "" {
		t.Errorf("graphql over the limit: %d", r.StatusCode)
	}
	// Someone else is unaffected.
	if r := call(t, http.MethodGet, e.gatewayURL+"/v1/products", e.keys.Token("patient"), "", nil); r.StatusCode != http.StatusOK {
		t.Errorf("another user: %d", r.StatusCode)
	}
}
