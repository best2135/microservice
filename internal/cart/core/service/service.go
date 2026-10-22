// Package service implements the cart use cases.
package service

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/drew/microservice/internal/cart/core/domain"
	"github.com/drew/microservice/internal/cart/core/port"
)

const (
	conflictRetries = 3
	expiryBatch     = 100
)

// Service implements port.CartService.
type Service struct {
	repo    port.CartRepository
	catalog port.Catalog
	orders  port.Orders
	clock   port.Clock
	ttl     time.Duration
}

var _ port.CartService = (*Service)(nil)

// New wires the service. ttl is how long an untouched cart lives.
func New(repo port.CartRepository, catalog port.Catalog, orders port.Orders, clock port.Clock, ttl time.Duration) *Service {
	return &Service{repo: repo, catalog: catalog, orders: orders, clock: clock, ttl: ttl}
}

func (s *Service) Get(ctx context.Context, customerID string) (domain.PricedCart, error) {
	c, err := s.load(ctx, customerID)
	if err != nil {
		return domain.PricedCart{}, err
	}
	return s.price(ctx, c)
}

// SetItem adds, changes or (qty 0) removes a product. Adding checks the
// product exists, so the cart never holds something that can't be ordered.
func (s *Service) SetItem(ctx context.Context, customerID, productID string, qty int) (domain.PricedCart, error) {
	if qty > 0 {
		quotes, err := s.catalog.Quotes(ctx, []string{productID})
		if err != nil {
			return domain.PricedCart{}, err
		}
		if _, ok := quotes[productID]; !ok {
			return domain.PricedCart{}, fmt.Errorf("%w: %s", domain.ErrProductNotFound, productID)
		}
	}
	return s.update(ctx, customerID, func(c *domain.Cart) error { return c.SetQuantity(productID, qty, s.clock.Now()) })
}

func (s *Service) SetCoupon(ctx context.Context, customerID, code string) (domain.PricedCart, error) {
	return s.update(ctx, customerID, func(c *domain.Cart) error { return c.SetCoupon(code, s.clock.Now()) })
}

func (s *Service) Clear(ctx context.Context, customerID string) error {
	c, err := s.repo.Find(ctx, customerID)
	if errors.Is(err, domain.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return s.repo.Delete(ctx, customerID, c.Version)
}

// Checkout asks the order service to place the order, then empties the cart.
//
// The idempotency key identifies this cart as it is now: its creation time
// (a new cart after a checkout is a different cart) plus its version (a
// changed cart is a different order). Retrying a checkout of the same cart
// (a double click, a timeout) returns the order already placed.
func (s *Service) Checkout(ctx context.Context, customerID string) (domain.OrderRef, error) {
	c, err := s.load(ctx, customerID)
	if err != nil {
		return domain.OrderRef{}, err
	}
	if c.Empty() {
		return domain.OrderRef{}, domain.ErrEmptyCart
	}
	key := fmt.Sprintf("cart:%d:%d", c.CreatedAt.UnixMicro(), c.Version)
	ref, err := s.orders.PlaceOrder(ctx, c.Items, c.CouponCode, key)
	if err != nil {
		return domain.OrderRef{}, fmt.Errorf("checkout: %w", err)
	}
	// The order exists now. If the cart changed meanwhile (another tab),
	// keep the newer cart: the customer is still shopping.
	if err := s.repo.Delete(ctx, customerID, c.Version); err != nil && !errors.Is(err, domain.ErrConflict) && !errors.Is(err, domain.ErrNotFound) {
		return ref, fmt.Errorf("checkout: order %s placed but cart not emptied: %w", ref.OrderID, err)
	}
	return ref, nil
}

func (s *Service) ExpireIdle(ctx context.Context) (int, error) {
	now := s.clock.Now()
	return s.repo.ExpireIdle(ctx, now.Add(-s.ttl), expiryBatch, func(c domain.Cart) domain.Event {
		return domain.ExpiredEvent(c, now)
	})
}

// load returns the customer's cart, or a new empty one.
func (s *Service) load(ctx context.Context, customerID string) (domain.Cart, error) {
	if customerID == "" {
		return domain.Cart{}, fmt.Errorf("%w: no customer", domain.ErrInvalidArgument)
	}
	c, err := s.repo.Find(ctx, customerID)
	if errors.Is(err, domain.ErrNotFound) {
		now := s.clock.Now()
		return domain.Cart{CustomerID: customerID, CreatedAt: now, UpdatedAt: now}, nil
	}
	return c, err
}

// update applies change with optimistic locking, retrying on conflict.
func (s *Service) update(ctx context.Context, customerID string, change func(*domain.Cart) error) (domain.PricedCart, error) {
	var err error
	for range conflictRetries {
		var c domain.Cart
		if c, err = s.load(ctx, customerID); err != nil {
			return domain.PricedCart{}, err
		}
		if err := change(&c); err != nil {
			return domain.PricedCart{}, err
		}
		if err = s.repo.Save(ctx, c); errors.Is(err, domain.ErrConflict) {
			continue
		} else if err != nil {
			return domain.PricedCart{}, err
		}
		c.Version++
		return s.price(ctx, c)
	}
	return domain.PricedCart{}, err
}

func (s *Service) price(ctx context.Context, c domain.Cart) (domain.PricedCart, error) {
	if c.Empty() {
		return domain.Price(c, nil), nil
	}
	ids := make([]string, len(c.Items))
	for i, it := range c.Items {
		ids[i] = it.ProductID
	}
	quotes, err := s.catalog.Quotes(ctx, ids)
	if err != nil {
		return domain.PricedCart{}, err
	}
	return domain.Price(c, quotes), nil
}
