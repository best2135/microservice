package e2e

import (
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

func kindsFor(ns []notification, orderID string) []string {
	var out []string
	for _, n := range ns {
		if n.OrderID == orderID {
			out = append(out, n.Kind)
		}
	}
	slices.Sort(out)
	return out
}

// TestNotificationsFollowTheOrder: notification hears every stream and
// writes to the customer, by name, at each step that matters to them.
func TestNotificationsFollowTheOrder(t *testing.T) {
	e := startWith(t, setup{shippingStep: 100 * time.Millisecond})

	delivered := e.placeOrder(t, "alice", `[{"product_id":"mouse","quantity":1}]`)
	e.waitStatus(t, "alice", delivered.ID, "DELIVERED")
	eventually(t, "confirmed, shipped, delivered", func() bool {
		return slices.Equal(kindsFor(e.notifications(t, "alice"), delivered.ID), []string{"order_confirmed", "order_delivered", "order_shipped"})
	})

	cancelled := e.placeOrder(t, "alice", `[{"product_id":"mouse","quantity":1}]`)
	e.waitStatus(t, "alice", cancelled.ID, "CONFIRMED")
	call(t, http.MethodPost, e.orderURL+"/v1/orders/"+cancelled.ID+"/cancel", e.keys.Token("alice"), "", nil)
	eventually(t, "cancelled and refunded", func() bool {
		got := kindsFor(e.notifications(t, "alice"), cancelled.ID)
		return slices.Contains(got, "order_cancelled") && slices.Contains(got, "refund_issued")
	})

	declined := e.placeOrder(t, "alice", `[{"product_id":"kb","quantity":3}]`) // over the card limit
	e.waitStatus(t, "alice", declined.ID, "FAILED")
	eventually(t, "payment declined message", func() bool {
		for _, n := range e.notifications(t, "alice") {
			if n.OrderID == declined.ID && n.Kind == "order_failed" {
				return strings.Contains(n.Message, "payment was declined") && strings.HasPrefix(n.Message, "Hi alice")
			}
		}
		return false
	})
}

// TestLowStockAlert: stock crossing a product's threshold alerts the admins
// (and only them).
func TestLowStockAlert(t *testing.T) {
	e := start(t)
	o := e.placeOrder(t, "alice", `[{"product_id":"kb","quantity":2}]`) // 3 → 1, threshold 2
	e.waitStatus(t, "alice", o.ID, "CONFIRMED")

	if resp := call(t, http.MethodGet, e.notificationURL+"/v1/notifications/admin", e.keys.Token("alice"), "", nil); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("customer reads admin alerts = %d, want 403", resp.StatusCode)
	}
	eventually(t, "admin low-stock alert", func() bool {
		var body struct {
			Notifications []notification `json:"notifications"`
		}
		call(t, http.MethodGet, e.notificationURL+"/v1/notifications/admin", e.keys.Token("ops", "admin"), "", &body)
		return len(body.Notifications) == 1 && body.Notifications[0].Kind == "low_stock" &&
			strings.Contains(body.Notifications[0].Message, "Keyboard (kb) has 1 left")
	})
}

// TestCartExpiryReminder: an abandoned cart turns into a friendly nudge.
func TestCartExpiryReminder(t *testing.T) {
	e := startWith(t, setup{cartTTL: 300 * time.Millisecond})
	e.ensureProfile(t, "alice")
	e.putItem(t, "alice", "kb", "1")
	eventually(t, "cart_expired notification", func() bool {
		for _, n := range e.notifications(t, "alice") {
			if n.Kind == "cart_expired" {
				return true
			}
		}
		return false
	})
}
