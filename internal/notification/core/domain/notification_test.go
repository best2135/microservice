package domain

import (
	"errors"
	"strings"
	"testing"
	"time"
)

var at = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func TestNewNotification_EveryKind(t *testing.T) {
	alice := Recipient{Name: "Alice", Email: "alice@example.com"}
	tests := []struct {
		ev   Event
		want string
	}{
		{Event{Kind: KindOrderConfirmed, AmountCents: 22550}, "Hi Alice, your order o1 is confirmed. Total: $225.50."},
		{Event{Kind: KindOrderFailed, Reason: "payment_declined"}, "your payment was declined"},
		{Event{Kind: KindOrderFailed, Reason: "out_of_stock"}, "out of stock. You haven't been charged."},
		{Event{Kind: KindOrderCancelled}, "has been cancelled"},
		{Event{Kind: KindRefundIssued, AmountCents: 999}, "refunded $9.99 for order o1"},
		{Event{Kind: KindOrderShipped, Carrier: "SimPost", Tracking: "SP1"}, "with SimPost. Tracking number: SP1."},
		{Event{Kind: KindOrderDelivered}, "has been delivered"},
		{Event{Kind: KindCartExpired, ItemCount: 3}, "cart with 3 item(s) expired"},
	}
	for _, tt := range tests {
		t.Run(string(tt.ev.Kind), func(t *testing.T) {
			tt.ev.ID, tt.ev.CustomerID, tt.ev.OrderID = "e1", "alice", "o1"
			n, err := NewNotification(tt.ev, alice, at)
			if err != nil || !strings.Contains(n.Message, tt.want) || n.Email != "alice@example.com" || n.Audience != AudienceCustomer {
				t.Fatalf("got %+v, %v; want message containing %q", n, err, tt.want)
			}
		})
	}
}

func TestNewNotification_NoProfile(t *testing.T) {
	n, err := NewNotification(Event{ID: "e1", Kind: KindOrderDelivered, CustomerID: "anon", OrderID: "o1"}, Recipient{}, at)
	if err != nil || n.Email != "" || !strings.HasPrefix(n.Message, "Hi, your order") {
		t.Fatalf("got %+v, %v", n, err)
	}
}

func TestNewNotification_LowStockGoesToAdmins(t *testing.T) {
	n, err := NewNotification(Event{ID: "e1", Kind: KindLowStock, ProductID: "kb", ProductName: "Keyboard", Stock: 4, Threshold: 5}, Recipient{Email: "x"}, at)
	if err != nil || n.Audience != AudienceAdmins || n.CustomerID != "" || n.Email != "" || !strings.Contains(n.Message, "Keyboard (kb) has 4 left") {
		t.Fatalf("got %+v, %v", n, err)
	}
}

func TestNewNotification_Rejects(t *testing.T) {
	for _, ev := range []Event{{Kind: KindOrderCancelled, CustomerID: "a"}, {ID: "e", Kind: KindOrderCancelled}, {ID: "e", CustomerID: "a", Kind: "refund_party"}} {
		if _, err := NewNotification(ev, Recipient{}, at); !errors.Is(err, ErrInvalidArgument) {
			t.Errorf("%+v: err = %v", ev, err)
		}
	}
}
