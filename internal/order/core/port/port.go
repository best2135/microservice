// Package port declares the boundaries of the order hexagon.
//
//	                driving side                       driven side
//	HTTP handler   ──▶ OrderService ──▶ [ core ] ──▶ OrderRepository  ◀── memory / postgres repo
//	NATS consumers ──▶                            │   (+ outbox, + coupons, one transaction)
//	                                              ──▶ InventoryClient ◀── gRPC client
//	                                              ──▶ CustomerClient  ◀── gRPC client
//	                                              ──▶ IDGenerator, Clock
//
// The core imports only this package and domain; it never sees net/http,
// gRPC, NATS or protobuf types.
package port

import (
	"context"
	"time"

	"github.com/drew/microservice/internal/order/core/domain"
)

// CreateOrderInput is the command for placing an order. CustomerID comes
// from the authenticated caller, never from the request body.
type CreateOrderInput struct {
	CustomerID string
	Lines      []domain.Line
	CouponCode string // optional
	// IdempotencyKey, if set, makes placing safe to retry: the same customer
	// and key always map to the same order, so a repeat returns the order
	// placed the first time instead of a second one.
	IdempotencyKey string
}

// OrderService is the driving port: the use cases this service offers.
type OrderService interface {
	// CreateOrder places an order. It returns at once with the order
	// PENDING; the saga then runs asynchronously.
	CreateOrder(ctx context.Context, in CreateOrderInput) (domain.Order, error)
	// GetOrder and CancelOrder return domain.ErrNotFound for orders the
	// actor may not see.
	GetOrder(ctx context.Context, actor domain.Actor, id string) (domain.Order, error)
	CancelOrder(ctx context.Context, actor domain.Actor, id string) (domain.Order, error)
	// ListOrders returns the actor's own orders, newest first, at most limit
	// of them (a limit outside 1..MaxListLimit means MaxListLimit).
	ListOrders(ctx context.Context, actor domain.Actor, limit int) ([]domain.Order, error)
	// HandleSagaEvent applies another service's report about an order and
	// returns the order as it now stands. It is idempotent: duplicates and
	// late arrivals come back as domain.Stale.
	HandleSagaEvent(ctx context.Context, orderID string, e domain.SagaEvent) (domain.Order, domain.Outcome, error)
	// Coupons are managed by admins.
	CreateCoupon(ctx context.Context, actor domain.Actor, in domain.CouponInput) (domain.Coupon, error)
	ListCoupons(ctx context.Context, actor domain.Actor) ([]domain.Coupon, error)
}

// OrderRepository is the driven port for persistence. Each method is one
// transaction covering the order, its outbox events and coupon redemptions.
type OrderRepository interface {
	// Create inserts a new order and its events (domain.ErrOrderExists if the
	// ID is taken, which then changes nothing). If the order uses a coupon,
	// one redemption is taken atomically: domain.ErrCouponExhausted if none
	// are left, even under concurrent orders.
	Create(ctx context.Context, o domain.Order, events ...domain.Event) error
	// Update saves o only if its stored version is still o.Version
	// (otherwise domain.ErrConflict), bumping the version. If releaseCoupon
	// is set, the order's coupon redemption is given back.
	Update(ctx context.Context, o domain.Order, releaseCoupon bool, events ...domain.Event) error
	// FindByID returns domain.ErrNotFound if the order does not exist.
	FindByID(ctx context.Context, id string) (domain.Order, error)
	// ListByCustomer returns up to limit of the customer's orders, newest
	// first (ties broken by ID, descending).
	ListByCustomer(ctx context.Context, customerID string, limit int) ([]domain.Order, error)
}

// MaxListLimit caps how many orders one ListOrders call returns.
const MaxListLimit = 100

// CouponRepository stores discount codes.
type CouponRepository interface {
	// CreateCoupon returns domain.ErrCouponExists for a duplicate code.
	CreateCoupon(ctx context.Context, c domain.Coupon) error
	// FindCoupon returns domain.ErrCouponInvalid for an unknown code.
	FindCoupon(ctx context.Context, code string) (domain.Coupon, error)
	ListCoupons(ctx context.Context) ([]domain.Coupon, error)
}

// InventoryClient is the driven port for the inventory service. The
// implementation must translate transport failures into domain errors
// (ErrProductNotFound, ErrInventoryUnavailable).
type InventoryClient interface {
	// GetProducts prices several products in one call, keyed by ID. An
	// unknown ID fails the whole call with ErrProductNotFound.
	GetProducts(ctx context.Context, ids []string) (map[string]domain.ProductQuote, error)
}

// CustomerClient is the driven port for the customer service. Implementations
// return ErrNoShippingAddress when the customer has no profile or no address,
// and ErrCustomerUnavailable when the service can't be reached.
type CustomerClient interface {
	ShippingAddress(ctx context.Context, customerID string) (domain.Address, error)
}

// IDGenerator creates order IDs.
type IDGenerator interface {
	NewID() string
	// IDFor derives a stable ID from parts (same parts, same ID).
	IDFor(parts ...string) string
}

// Clock abstracts time so tests are deterministic.
type Clock interface {
	Now() time.Time
}
