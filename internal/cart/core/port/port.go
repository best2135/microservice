// Package port declares the boundaries of the cart hexagon.
//
//	            driving side                     driven side
//	HTTP handler  ──▶ CartService ──▶ [ core ] ──▶ CartRepository ◀── memory / postgres (+ outbox)
//	expiry worker ──▶                          ──▶ Catalog        ◀── inventory gRPC (prices for display)
//	                                           ──▶ Orders         ◀── order gRPC (checkout, token relay)
//	                                           ──▶ Clock
package port

import (
	"context"
	"time"

	"github.com/drew/microservice/internal/cart/core/domain"
)

// CartService is the driving port. customerID is the authenticated caller.
type CartService interface {
	Get(ctx context.Context, customerID string) (domain.PricedCart, error)
	SetItem(ctx context.Context, customerID, productID string, qty int) (domain.PricedCart, error)
	SetCoupon(ctx context.Context, customerID, code string) (domain.PricedCart, error)
	Clear(ctx context.Context, customerID string) error
	// Checkout turns the cart into an order and empties it. Safe to retry:
	// the same cart contents always map to the same order.
	Checkout(ctx context.Context, customerID string) (domain.OrderRef, error)
	// ExpireIdle discards carts untouched for longer than the TTL and
	// reports how many. The expiry worker calls it on a timer.
	ExpireIdle(ctx context.Context) (int, error)
}

// CartRepository stores carts.
type CartRepository interface {
	// Find returns domain.ErrNotFound if the customer has no cart.
	Find(ctx context.Context, customerID string) (domain.Cart, error)
	// Save inserts (Version 0) or replaces the cart if its stored version is
	// still c.Version; domain.ErrConflict otherwise.
	Save(ctx context.Context, c domain.Cart) error
	// Delete removes the cart if its stored version is still version.
	Delete(ctx context.Context, customerID string, version int) error
	// ExpireIdle deletes up to limit carts last updated before cutoff,
	// recording event(cart) for each in the outbox. Carts locked by another
	// replica are skipped.
	ExpireIdle(ctx context.Context, cutoff time.Time, limit int, event func(domain.Cart) domain.Event) (int, error)
}

// Catalog prices products for display. Unknown products are absent from
// the result; domain.ErrUnavailable if the catalogue can't be reached.
type Catalog interface {
	Quotes(ctx context.Context, productIDs []string) (map[string]domain.Quote, error)
}

// Orders places orders on behalf of the caller in ctx.
type Orders interface {
	PlaceOrder(ctx context.Context, items []domain.Item, couponCode, idempotencyKey string) (domain.OrderRef, error)
}

// Clock abstracts time so tests are deterministic.
type Clock interface {
	Now() time.Time
}
