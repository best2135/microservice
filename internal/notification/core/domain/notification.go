// Package domain holds the notification model: which events become which
// messages, and for whom. Standard library only.
package domain

import (
	"errors"
	"fmt"
	"time"
)

var (
	ErrInvalidArgument = errors.New("invalid argument")
	ErrForbidden       = errors.New("forbidden")
	// ErrNoRecipient: the customer has no profile, so there's no email to
	// send to. The notification is still recorded (in-app).
	ErrNoRecipient = errors.New("no recipient on file")
)

// Kind is what a notification is about.
type Kind string

const (
	KindOrderConfirmed Kind = "order_confirmed"
	KindOrderFailed    Kind = "order_failed"
	KindOrderCancelled Kind = "order_cancelled"
	KindRefundIssued   Kind = "refund_issued"
	KindOrderShipped   Kind = "order_shipped"
	KindOrderDelivered Kind = "order_delivered"
	KindCartExpired    Kind = "cart_expired"
	KindLowStock       Kind = "low_stock" // for admins
)

// Audience is who a notification is for.
type Audience string

const (
	AudienceCustomer Audience = "customer"
	AudienceAdmins   Audience = "admins"
)

// Event is this service's view of anything worth telling someone about:
// only the fields it needs, whatever else the publisher sends.
type Event struct {
	ID         string // the publisher's event ID: our idempotency key
	Kind       Kind
	CustomerID string // empty for admin alerts
	OrderID    string
	OccurredAt time.Time

	AmountCents int64  // confirmed, refunded
	Reason      string // failed
	Carrier     string // shipped
	Tracking    string // shipped
	ItemCount   int    // cart expired
	ProductID   string // low stock
	ProductName string // low stock
	Stock       int    // low stock
	Threshold   int    // low stock
}

// Recipient is how to reach a customer, from the customer service.
type Recipient struct {
	Name  string
	Email string
}

// Notification is a message sent to a customer or to the admins. Its ID is
// the ID of the event that caused it, so one event can never produce two.
type Notification struct {
	ID         string
	Audience   Audience
	CustomerID string
	Email      string // where it was sent; empty if nobody was on file
	OrderID    string
	Kind       Kind
	Message    string
	CreatedAt  time.Time
}

// NewNotification renders the message for ev to r (zero Recipient: no
// profile, so no greeting by name and no email).
func NewNotification(ev Event, r Recipient, now time.Time) (Notification, error) {
	if ev.ID == "" {
		return Notification{}, fmt.Errorf("%w: event id is required", ErrInvalidArgument)
	}
	n := Notification{ID: ev.ID, Audience: AudienceCustomer, CustomerID: ev.CustomerID, Email: r.Email, OrderID: ev.OrderID, Kind: ev.Kind, CreatedAt: now}
	if ev.Kind == KindLowStock {
		n.Audience, n.CustomerID, n.Email = AudienceAdmins, "", ""
		n.Message = fmt.Sprintf("Low stock: %s (%s) has %d left, below its threshold of %d.", ev.ProductName, ev.ProductID, ev.Stock, ev.Threshold)
		return n, nil
	}
	if ev.CustomerID == "" {
		return Notification{}, fmt.Errorf("%w: %s event without a customer", ErrInvalidArgument, ev.Kind)
	}
	hi := "Hi"
	if r.Name != "" {
		hi = "Hi " + r.Name
	}
	switch ev.Kind {
	case KindOrderConfirmed:
		n.Message = fmt.Sprintf("%s, your order %s is confirmed. Total: %s. We'll let you know when it ships.", hi, ev.OrderID, money(ev.AmountCents))
	case KindOrderFailed:
		n.Message = fmt.Sprintf("%s, we couldn't complete your order %s: %s", hi, ev.OrderID, failureText(ev.Reason))
	case KindOrderCancelled:
		n.Message = fmt.Sprintf("%s, your order %s has been cancelled.", hi, ev.OrderID)
	case KindRefundIssued:
		n.Message = fmt.Sprintf("%s, we've refunded %s for order %s. It can take a few days to show up.", hi, money(ev.AmountCents), ev.OrderID)
	case KindOrderShipped:
		n.Message = fmt.Sprintf("%s, your order %s is on its way with %s. Tracking number: %s.", hi, ev.OrderID, ev.Carrier, ev.Tracking)
	case KindOrderDelivered:
		n.Message = fmt.Sprintf("%s, your order %s has been delivered. Enjoy!", hi, ev.OrderID)
	case KindCartExpired:
		n.Message = fmt.Sprintf("%s, your cart with %d item(s) expired after a while without changes. Come back any time!", hi, ev.ItemCount)
	default:
		return Notification{}, fmt.Errorf("%w: unknown kind %q", ErrInvalidArgument, ev.Kind)
	}
	return n, nil
}

func failureText(reason string) string {
	switch reason {
	case "out_of_stock":
		return "an item is out of stock. You haven't been charged."
	case "unknown_product":
		return "an item is no longer sold. You haven't been charged."
	case "payment_declined":
		return "your payment was declined. Please try another card."
	}
	return "something went wrong on our side. You haven't been charged."
}

func money(cents int64) string { return fmt.Sprintf("$%d.%02d", cents/100, cents%100) }

// Actor is the authenticated caller.
type Actor struct {
	ID    string
	Admin bool
}
