// Package port declares the boundaries of the gateway hexagon.
//
//	driving side                                    driven side
//	REST proxy  ──────────────────────────────────▶ the services (raw HTTP)
//	GraphQL     ──▶ resolvers ──▶ Shop ────────────▶ the services' REST APIs (+ inventory gRPC)
//	            ──▶ Watcher ───▶ Shop + Hub ◀────── NATS events ("order X changed")
//
// The core never sees net/http, gRPC, NATS or GraphQL types. Calls act for
// the end user: adapters forward the caller's token, so every service still
// decides for itself what that user may see and do.
package port

import (
	"context"

	"github.com/drew/microservice/internal/gateway/core/domain"
)

// Shop is everything the gateway asks of the services. Implementations
// return domain errors (wrapped in *domain.BackendError where the service
// explained itself).
type Shop interface {
	Products(ctx context.Context) ([]domain.Product, error)
	Product(ctx context.Context, id string) (domain.Product, error)
	// ProductsByID loads several products in one call; unknown IDs are
	// simply missing from the result.
	ProductsByID(ctx context.Context, ids []string) (map[string]domain.Product, error)
	CreateProduct(ctx context.Context, in domain.ProductInput) (domain.Product, error)

	Me(ctx context.Context) (domain.Customer, error)
	UpdateProfile(ctx context.Context, in domain.ProfileInput) (domain.Customer, error)

	Cart(ctx context.Context) (domain.Cart, error)
	SetCartItem(ctx context.Context, productID string, quantity int) (domain.Cart, error)
	SetCartCoupon(ctx context.Context, code string) (domain.Cart, error)
	ClearCart(ctx context.Context) error
	// Checkout turns the cart into an order and returns the order's ID.
	Checkout(ctx context.Context) (orderID string, err error)

	PlaceOrder(ctx context.Context, in domain.PlaceOrderInput) (domain.Order, error)
	Order(ctx context.Context, id string) (domain.Order, error)
	Orders(ctx context.Context, limit int) ([]domain.Order, error)
	CancelOrder(ctx context.Context, id string) (domain.Order, error)

	// Payment and Shipment return domain.ErrNotFound until the service has
	// seen the order.
	Payment(ctx context.Context, orderID string) (domain.Payment, error)
	Shipment(ctx context.Context, orderID string) (domain.Shipment, error)

	Notifications(ctx context.Context) ([]domain.Notification, error)
	AdminAlerts(ctx context.Context) ([]domain.Notification, error)

	Coupons(ctx context.Context) ([]domain.Coupon, error)
	CreateCoupon(ctx context.Context, c domain.Coupon) (domain.Coupon, error)
}

// Changes tells the core that something happened to an order. The NATS
// adapter feeds it from the services' events; it carries no payload because
// the watcher re-reads the order as the user anyway.
type Changes interface {
	// Subscribe returns a channel that receives a signal whenever orderID may
	// have changed (signals coalesce: a slow reader sees one, not a backlog),
	// and a function to stop.
	Subscribe(orderID string) (signals <-chan struct{}, stop func())
}
