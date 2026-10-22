// Package port declares the boundaries of the payment hexagon.
//
//	             driving side                     driven side
//	NATS consumers ──▶ PaymentService ──▶ [ core ] ──▶ PaymentRepository ◀── memory / postgres (+ outbox)
//	HTTP handler   ──▶                             ──▶ PaymentProvider   ◀── fake provider (Stripe stand-in)
//	                                               ──▶ Clock
package port

import (
	"context"
	"time"

	"github.com/drew/microservice/internal/payment/core/domain"
)

// PaymentService is the driving port.
type PaymentService interface {
	// RecordIntent handles orders.placed.
	RecordIntent(ctx context.Context, orderID, customerID string, amountCents int64) (domain.Payment, error)
	// Charge handles inventory.stock_reserved. domain.ErrIntentUnknown if
	// orders.placed hasn't arrived yet (retry later).
	Charge(ctx context.Context, orderID string) (domain.Payment, error)
	// Cancel handles orders.cancelled: never charge, or refund.
	Cancel(ctx context.Context, orderID string) (domain.Payment, error)
	// Get returns an order's payment to its customer or an admin.
	Get(ctx context.Context, actor domain.Actor, orderID string) (domain.Payment, error)
}

// PaymentRepository stores payments; events go to the outbox in the same
// transaction.
type PaymentRepository interface {
	// Insert stores a new payment, or returns domain.ErrConflict if one
	// already exists for the order.
	Insert(ctx context.Context, p domain.Payment, events ...domain.Event) error
	// Update saves p only if its stored version is still p.Version
	// (otherwise domain.ErrConflict), bumping the version.
	Update(ctx context.Context, p domain.Payment, events ...domain.Event) error
	// FindByOrder returns domain.ErrNotFound if there is no payment.
	FindByOrder(ctx context.Context, orderID string) (domain.Payment, error)
}

// PaymentProvider is the card processor (Stripe, Adyen...). Both calls are
// idempotent per key: repeating a call with the same key never charges or
// refunds twice, which is what makes retries after a crash safe.
type PaymentProvider interface {
	// Charge returns the provider's reference, an error wrapping
	// domain.ErrDeclined for a definitive no, or any other error for a
	// transient failure.
	Charge(ctx context.Context, key, customerID string, amountCents int64) (ref string, err error)
	Refund(ctx context.Context, key, ref string, amountCents int64) error
}

// Clock abstracts time so tests are deterministic.
type Clock interface {
	Now() time.Time
}
