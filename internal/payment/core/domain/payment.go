// Package domain holds the payment model: one Payment per order, moved
// through a small state machine by saga events. Standard library only.
package domain

import (
	"errors"
	"fmt"
	"time"
)

var (
	ErrNotFound        = errors.New("payment not found")
	ErrInvalidArgument = errors.New("invalid argument")
	ErrConflict        = errors.New("payment was modified concurrently")
	// ErrDeclined is a definitive "no" from the provider: retrying won't help.
	ErrDeclined = errors.New("payment declined")
	// ErrIntentUnknown means a step arrived before orders.placed told us the
	// amount. Retrying later fixes it.
	ErrIntentUnknown = errors.New("payment intent not yet known")
)

// Status of an order's payment.
//
//	(none) ──orders.placed──▶ AWAITING_STOCK ──stock reserved──▶ CHARGED ──cancel──▶ REFUNDED
//	   │                          │                      └─▶ DECLINED
//	   └──cancel first──▶ CANCELLED ◀──cancel────┘   (never charged)
type Status string

const (
	StatusAwaitingStock Status = "AWAITING_STOCK"
	StatusCharged       Status = "CHARGED"
	StatusDeclined      Status = "DECLINED"
	StatusRefunded      Status = "REFUNDED"
	StatusCancelled     Status = "CANCELLED"
)

// Payment is payment's record of one order. The amount comes from
// orders.placed, so payment never has to ask order for it.
type Payment struct {
	OrderID       string
	CustomerID    string
	AmountCents   int64
	Status        Status
	ProviderRef   string // the provider's charge ID, once charged
	FailureReason string
	Version       int // optimistic locking, like orders
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// NewIntent records that an order will need paying once stock is reserved.
func NewIntent(orderID, customerID string, amountCents int64, now time.Time) (Payment, error) {
	switch {
	case orderID == "" || customerID == "":
		return Payment{}, fmt.Errorf("%w: order and customer are required", ErrInvalidArgument)
	case amountCents < 0:
		return Payment{}, fmt.Errorf("%w: amount must not be negative", ErrInvalidArgument)
	}
	return Payment{OrderID: orderID, CustomerID: customerID, AmountCents: amountCents, Status: StatusAwaitingStock, CreatedAt: now, UpdatedAt: now}, nil
}

// Tombstone records a cancellation that arrived before orders.placed, so the
// late intent is ignored and nothing is ever charged.
func Tombstone(orderID string, now time.Time) Payment {
	return Payment{OrderID: orderID, Status: StatusCancelled, CreatedAt: now, UpdatedAt: now}
}

// VisibleTo: the paying customer, or an admin.
func (p Payment) VisibleTo(actorID string, admin bool) bool {
	return admin || (actorID != "" && actorID == p.CustomerID)
}

// EventType names something payment announces.
type EventType string

const (
	EventSucceeded EventType = "payments.succeeded"
	EventFailed    EventType = "payments.failed"
	EventRefunded  EventType = "payments.refunded"
)

// Event is a fact payment publishes through its outbox.
type Event struct {
	ID         string
	Type       EventType
	Payment    Payment
	OccurredAt time.Time
}

// NewEvent snapshots p.
func NewEvent(t EventType, p Payment, at time.Time) Event {
	return Event{ID: string(t) + ":" + p.OrderID, Type: t, Payment: p, OccurredAt: at}
}

// Actor is the authenticated caller.
type Actor struct {
	ID    string
	Admin bool
}
