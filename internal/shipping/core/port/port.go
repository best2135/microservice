// Package port declares the boundaries of the shipping hexagon.
//
//	              driving side                      driven side
//	NATS consumers  ──▶ ShippingService ──▶ [ core ] ──▶ ShipmentRepository ◀── memory / postgres (+ outbox)
//	courier worker  ──▶                              ──▶ TrackingNumbers, Clock
//	HTTP handler    ──▶
package port

import (
	"context"
	"time"

	"github.com/drew/microservice/internal/shipping/core/domain"
)

// ShippingService is the driving port.
type ShippingService interface {
	// RecordPending handles orders.placed: remember the address.
	RecordPending(ctx context.Context, orderID, customerID string, a domain.Address) (domain.Shipment, error)
	// Activate handles payments.succeeded: start packing.
	// domain.ErrUnknownOrder if orders.placed hasn't arrived yet.
	Activate(ctx context.Context, orderID string) (domain.Shipment, error)
	// Cancel handles orders.cancelled and orders.failed.
	Cancel(ctx context.Context, orderID string) (domain.Shipment, error)
	// AdvanceDue moves every due parcel one courier step and reports how many
	// moved. The courier worker calls it on a timer.
	AdvanceDue(ctx context.Context) (int, error)
	// Get returns an order's shipment to its customer or an admin.
	Get(ctx context.Context, actor domain.Actor, orderID string) (domain.Shipment, error)
}

// ShipmentRepository stores shipments; events go to the outbox in the same
// transaction.
type ShipmentRepository interface {
	// Insert stores a new shipment, or domain.ErrConflict if one exists.
	Insert(ctx context.Context, s domain.Shipment, events ...domain.Event) error
	// Update saves s only if its stored version is still s.Version.
	Update(ctx context.Context, s domain.Shipment, events ...domain.Event) error
	FindByOrder(ctx context.Context, orderID string) (domain.Shipment, error)
	// ClaimDue locks up to limit shipments whose NextStepAt <= now, lets fn
	// change each and return an event (or nil), and saves them. Shipments
	// locked by another replica are skipped, not waited for, so any number
	// of couriers can run at once without moving a parcel twice.
	ClaimDue(ctx context.Context, now time.Time, limit int, fn func(*domain.Shipment) *domain.Event) (int, error)
}

// TrackingNumbers issues carrier tracking numbers.
type TrackingNumbers interface {
	NewTrackingNumber() string
}

// Clock abstracts time so tests are deterministic.
type Clock interface {
	Now() time.Time
}
