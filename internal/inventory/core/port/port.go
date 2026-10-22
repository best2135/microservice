// Package port declares the boundaries of the inventory hexagon.
//
//   - Driving (inbound) ports are what the outside world calls: the HTTP and
//     gRPC adapters and the NATS consumers depend on InventoryService.
//   - Driven (outbound) ports are what the core needs from the outside world:
//     the core depends on ProductRepository, and adapters implement it.
//
// Dependencies always point inward: adapters -> port <- core.
package port

import (
	"context"
	"time"

	"github.com/drew/microservice/internal/inventory/core/domain"
)

// CreateProductInput is the command for adding a product.
type CreateProductInput struct {
	Name              string
	PriceCents        int64
	Stock             int
	LowStockThreshold int
}

// InventoryService is the driving port implemented by core/service.
type InventoryService interface {
	CreateProduct(ctx context.Context, in CreateProductInput) (domain.Product, error)
	GetProduct(ctx context.Context, id string) (domain.Product, error)
	// GetProducts returns the products in ids order, or domain.ErrNotFound
	// naming the first unknown ID.
	GetProducts(ctx context.Context, ids []string) ([]domain.Product, error)
	ListProducts(ctx context.Context) ([]domain.Product, error)
	// ReserveForOrder handles orders.placed: reserve every line or none.
	// Idempotent per order; the result is the order's reservation and
	// whether this call changed it.
	ReserveForOrder(ctx context.Context, orderID string, lines []domain.StockLine) (domain.Reservation, bool, error)
	// ReleaseForOrder handles orders.cancelled and payments.failed: give back
	// whatever the order holds. Idempotent per order.
	ReleaseForOrder(ctx context.Context, orderID string) (domain.Reservation, bool, error)
}

// ReservationFunc decides what happens to one order's stock. It gets the
// order's reservation (nil if none) and the locked products, may change the
// products, and returns the new reservation (nil: change nothing at all)
// plus events to publish.
type ReservationFunc func(r *domain.Reservation, products map[string]*domain.Product) (*domain.Reservation, []domain.Event, error)

// ProductRepository is the driven port for product persistence.
type ProductRepository interface {
	Create(ctx context.Context, p domain.Product) error
	FindByID(ctx context.Context, id string) (domain.Product, error)
	// FindMany returns the products with ids, in any order; unknown IDs are
	// simply absent.
	FindMany(ctx context.Context, ids []string) ([]domain.Product, error)
	List(ctx context.Context) ([]domain.Product, error)
	// UpdateForOrder is the unit of work behind reservations. In one
	// transaction it locks orderID's reservation and the products in ids
	// plus those on the reservation, calls fn, and stores the new
	// reservation, the changed products and the events, or nothing if fn
	// returns an error or a nil reservation. Concurrent calls for the same
	// order run one after the other.
	UpdateForOrder(ctx context.Context, orderID string, ids []string, fn ReservationFunc) error
	// FindReservation returns domain.ErrNotFound if the order has none.
	FindReservation(ctx context.Context, orderID string) (domain.Reservation, error)
}

// IDGenerator is a driven port so tests can use deterministic IDs.
type IDGenerator interface {
	NewID() string
}

// Clock abstracts time so tests are deterministic.
type Clock interface {
	Now() time.Time
}
