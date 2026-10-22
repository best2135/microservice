package domain

import (
	"slices"
	"time"
)

// EventType names a fact about an order that other services may react to.
type EventType string

const (
	EventOrderPlaced    EventType = "order.placed"
	EventOrderConfirmed EventType = "order.confirmed"
	EventOrderFailed    EventType = "order.failed"
	EventOrderCancelled EventType = "order.cancelled"
)

// Event records that something happened to an order. Events are stored with
// the order in one transaction (the outbox) and published afterwards.
type Event struct {
	// ID is deterministic, "<type>:<order id>", because each fact happens at
	// most once per order. Re-recording it is a no-op, and consumers can use
	// it as an idempotency key.
	ID         string
	Type       EventType
	Order      Order
	OccurredAt time.Time
	// PreviousStatus is set on cancellation: it tells participants what has
	// to be undone.
	PreviousStatus Status
}

// NewEvent snapshots o as of at.
func NewEvent(t EventType, o Order, at time.Time) Event {
	o.Items = slices.Clone(o.Items)
	return Event{ID: string(t) + ":" + o.ID, Type: t, Order: o, OccurredAt: at}
}

// EventForStatus is the event order publishes when it enters s, if any.
// Intermediate statuses (AWAITING_PAYMENT, SHIPPED, DELIVERED) publish
// nothing: the services that caused them already announced the fact.
func EventForStatus(s Status) (EventType, bool) {
	switch s {
	case StatusConfirmed:
		return EventOrderConfirmed, true
	case StatusFailed:
		return EventOrderFailed, true
	case StatusCancelled:
		return EventOrderCancelled, true
	}
	return "", false
}
