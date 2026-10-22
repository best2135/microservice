package e2e

import (
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

type cartView struct {
	Items []struct {
		ProductID string `json:"product_id"`
		Quantity  int    `json:"quantity"`
	} `json:"items"`
	CouponCode    string `json:"coupon_code"`
	SubtotalCents int64  `json:"subtotal_cents"`
}

func (e *env) putItem(t *testing.T, customer, product, qty string) *http.Response {
	t.Helper()
	return call(t, http.MethodPut, e.cartURL+"/v1/cart/items/"+product, e.keys.Token(customer), `{"quantity":`+qty+`}`, nil)
}

// TestCartCheckout: build a basket, add a coupon, check out. Checkout is a
// gRPC call to order carrying the shopper's own token, so the order is
// theirs; then the saga runs as for any order.
func TestCartCheckout(t *testing.T) {
	e := start(t)
	alice := e.keys.Token("alice")
	call(t, http.MethodPost, e.orderURL+"/v1/coupons", e.keys.Token("ops", "admin"),
		`{"code":"CART10","percent_off":10,"expires_at":"2099-01-01T00:00:00Z","max_redemptions":5}`, nil)

	e.putItem(t, "alice", "kb", "1")
	e.putItem(t, "alice", "mouse", "2")
	if resp := e.putItem(t, "alice", "ghost", "1"); resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("unknown product = %d, want 422", resp.StatusCode)
	}
	call(t, http.MethodPut, e.cartURL+"/v1/cart/coupon", alice, `{"code":"cart10"}`, nil)
	var c cartView
	call(t, http.MethodGet, e.cartURL+"/v1/cart", alice, "", &c)
	if len(c.Items) != 2 || c.SubtotalCents != 15000 || c.CouponCode != "CART10" {
		t.Fatalf("cart = %+v", c)
	}

	// No address yet: order refuses, and the cart is kept.
	if resp := call(t, http.MethodPost, e.cartURL+"/v1/cart/checkout", alice, "", nil); resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("checkout without address = %d, want 422", resp.StatusCode)
	}
	e.ensureProfile(t, "alice")

	var out struct {
		OrderID    string `json:"order_id"`
		Status     string `json:"status"`
		TotalCents int64  `json:"total_cents"`
	}
	resp := call(t, http.MethodPost, e.cartURL+"/v1/cart/checkout", alice, "", &out)
	if resp.StatusCode != http.StatusAccepted || out.Status != "PENDING" || out.TotalCents != 13500 {
		t.Fatalf("checkout = %d %+v", resp.StatusCode, out)
	}
	if !strings.HasSuffix(resp.Header.Get("Location"), "/v1/orders/"+out.OrderID) {
		t.Fatalf("Location = %q", resp.Header.Get("Location"))
	}
	o := e.waitStatus(t, "alice", out.OrderID, "CONFIRMED") // readable by alice: it's hers
	if o.CustomerID != "alice" || o.DiscountCents != 1500 {
		t.Fatalf("order = %+v", o)
	}
	call(t, http.MethodGet, e.cartURL+"/v1/cart", alice, "", &c)
	if len(c.Items) != 0 {
		t.Fatalf("cart not emptied: %+v", c)
	}
	if resp := call(t, http.MethodPost, e.cartURL+"/v1/cart/checkout", alice, "", nil); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("empty checkout = %d, want 400", resp.StatusCode)
	}

	// A new cart is a new order, not a replay of the previous checkout.
	e.putItem(t, "alice", "mouse", "1")
	first := out.OrderID
	call(t, http.MethodPost, e.cartURL+"/v1/cart/checkout", alice, "", &out)
	if out.OrderID == first || out.Status != "PENDING" {
		t.Fatalf("second checkout returned %+v; want a new PENDING order", out)
	}
}

// TestCheckoutIsOneTrace: cart → order over gRPC, then the saga, one trace.
func TestCheckoutIsOneTrace(t *testing.T) {
	e := start(t)
	e.ensureProfile(t, "alice")
	e.putItem(t, "alice", "mouse", "1")
	var out struct {
		OrderID string `json:"order_id"`
	}
	call(t, http.MethodPost, e.cartURL+"/v1/cart/checkout", e.keys.Token("alice"), "", &out)
	e.waitStatus(t, "alice", out.OrderID, "CONFIRMED")
	eventually(t, "checkout trace reaches payment", func() bool {
		root, _ := findRoot(t, e, "POST /v1/cart/checkout")
		got := spanNames(e, root.SpanContext().TraceID())
		return slices.Contains(got, "order.v1.OrderService/PlaceOrder") && slices.Contains(got, "payment_provider.charge")
	})
}

func TestCartExpiry(t *testing.T) {
	e := startWith(t, setup{cartTTL: 300 * time.Millisecond})
	e.putItem(t, "alice", "kb", "1")
	eventually(t, "idle cart discarded", func() bool {
		var c cartView
		call(t, http.MethodGet, e.cartURL+"/v1/cart", e.keys.Token("alice"), "", &c)
		return len(c.Items) == 0
	})
	eventually(t, "carts.expired published", func() bool {
		for _, s := range e.spans.Ended() {
			if s.Name() == "publish carts.expired" {
				return true
			}
		}
		return false
	})
}
