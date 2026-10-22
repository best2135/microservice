// Package domain holds the shipment model and its state machine. Standard
// library only.
package domain

import (
	"errors"
	"fmt"
	"time"
)

var (
	ErrNotFound        = errors.New("shipment not found")
	ErrInvalidArgument = errors.New("invalid argument")
	ErrConflict        = errors.New("shipment was modified concurrently")
	// ErrUnknownOrder means payments.succeeded arrived before orders.placed
	// told us where to ship. Retrying later fixes it.
	ErrUnknownOrder = errors.New("shipment not yet known")
)

// Status of an order's shipment.
//
//	(none) ──orders.placed──▶ AWAITING_PAYMENT ──paid──▶ PACKING ──courier──▶ SHIPPED ──courier──▶ DELIVERED
//	   │                            │                     │
//	   └─cancel first─▶ CANCELLED ◀─┴──── cancel/failed ──┘   (once SHIPPED it's too late)
type Status string

const (
	StatusAwaitingPayment Status = "AWAITING_PAYMENT"
	StatusPacking         Status = "PACKING"
	StatusShipped         Status = "SHIPPED"
	StatusDelivered       Status = "DELIVERED"
	StatusCancelled       Status = "CANCELLED"
)

// Address is where the parcel goes, copied from orders.placed.
type Address struct {
	Name, Line1, Line2, City, PostalCode, Country string
}

// Shipment is shipping's record of one order.
type Shipment struct {
	OrderID        string
	CustomerID     string
	Address        Address
	Status         Status
	Carrier        string
	TrackingNumber string
	// NextStepAt is when the courier simulator should move the parcel on
	// (PACKING → SHIPPED → DELIVERED). Zero when nothing is scheduled.
	NextStepAt time.Time
	Version    int
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

// NewPending records where an order will ship once it's paid for.
func NewPending(orderID, customerID string, a Address, now time.Time) (Shipment, error) {
	if orderID == "" || customerID == "" || a.Line1 == "" || a.Country == "" {
		return Shipment{}, fmt.Errorf("%w: order, customer and address are required", ErrInvalidArgument)
	}
	return Shipment{OrderID: orderID, CustomerID: customerID, Address: a, Status: StatusAwaitingPayment, CreatedAt: now, UpdatedAt: now}, nil
}

// Tombstone records a cancellation that arrived before orders.placed.
func Tombstone(orderID string, now time.Time) Shipment {
	return Shipment{OrderID: orderID, Status: StatusCancelled, CreatedAt: now, UpdatedAt: now}
}

// Activate starts packing once the order is paid for. Returns false if
// there's nothing to do (already moving, or cancelled).
func (s *Shipment) Activate(now time.Time, step time.Duration) bool {
	if s.Status != StatusAwaitingPayment {
		return false
	}
	s.Status, s.NextStepAt, s.UpdatedAt = StatusPacking, now.Add(step), now
	return true
}

// Cancel stops the parcel if it hasn't left. Returns false if there's
// nothing to do, including when it already shipped (too late: the order
// service records that as a conflict).
func (s *Shipment) Cancel(now time.Time) bool {
	if s.Status != StatusAwaitingPayment && s.Status != StatusPacking {
		return false
	}
	s.Status, s.NextStepAt, s.UpdatedAt = StatusCancelled, time.Time{}, now
	return true
}

// Advance is one courier step for a due shipment: PACKING → SHIPPED (with
// a tracking number) → DELIVERED. It returns the event to publish, if any.
func (s *Shipment) Advance(now time.Time, step time.Duration, tracking string) (EventType, bool) {
	if s.NextStepAt.IsZero() || now.Before(s.NextStepAt) {
		return "", false
	}
	switch s.Status {
	case StatusPacking:
		s.Status, s.Carrier, s.TrackingNumber = StatusShipped, Carrier, tracking
		s.NextStepAt, s.UpdatedAt = now.Add(step), now
		return EventShipped, true
	case StatusShipped:
		s.Status, s.NextStepAt, s.UpdatedAt = StatusDelivered, time.Time{}, now
		return EventDelivered, true
	}
	return "", false
}

// Carrier is the simulated courier's name.
const Carrier = "SimPost"

// VisibleTo: the customer, or an admin.
func (s Shipment) VisibleTo(actorID string, admin bool) bool {
	return admin || (actorID != "" && actorID == s.CustomerID)
}

// EventType names something shipping announces.
type EventType string

const (
	EventShipped   EventType = "shipments.shipped"
	EventDelivered EventType = "shipments.delivered"
)

// Event is a fact shipping publishes through its outbox.
type Event struct {
	ID         string
	Type       EventType
	Shipment   Shipment
	OccurredAt time.Time
}

// NewEvent snapshots s.
func NewEvent(t EventType, s Shipment, at time.Time) Event {
	return Event{ID: string(t) + ":" + s.OrderID, Type: t, Shipment: s, OccurredAt: at}
}

// Actor is the authenticated caller.
type Actor struct {
	ID    string
	Admin bool
}
