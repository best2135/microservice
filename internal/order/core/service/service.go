// Package service implements the order use cases. It orchestrates the domain
// and the driven ports; it contains no transport or storage code.
package service

import (
	"context"
	"errors"
	"fmt"

	"github.com/drew/microservice/internal/order/core/domain"
	"github.com/drew/microservice/internal/order/core/port"
)

// conflictRetries bounds the optimistic-locking retry loop. Conflicts only
// happen when two events for the same order are handled at the same
// instant, so a couple of retries always suffice in practice.
const conflictRetries = 3

// Service implements port.OrderService.
type Service struct {
	repo      port.OrderRepository
	coupons   port.CouponRepository
	inventory port.InventoryClient
	customers port.CustomerClient
	ids       port.IDGenerator
	clock     port.Clock
}

var _ port.OrderService = (*Service)(nil)

// Deps are the driven ports the service needs.
type Deps struct {
	Orders    port.OrderRepository
	Coupons   port.CouponRepository
	Inventory port.InventoryClient
	Customers port.CustomerClient
	IDs       port.IDGenerator
	Clock     port.Clock
}

// New wires the service to its driven ports.
func New(d Deps) *Service {
	return &Service{
		repo: d.Orders, coupons: d.Coupons, inventory: d.Inventory,
		customers: d.Customers, ids: d.IDs, clock: d.Clock,
	}
}

// CreateOrder prices the order, applies any coupon and stores it PENDING
// together with an OrderPlaced event. That's all it does synchronously:
// reserving stock, taking payment and shipping happen in other services
// reacting to the event (the saga). Nothing outside this service is touched
// before the save, so there is nothing to undo if it fails.
func (s *Service) CreateOrder(ctx context.Context, in port.CreateOrderInput) (domain.Order, error) {
	if err := domain.ValidateRequest(in.CustomerID, in.Lines); err != nil {
		return domain.Order{}, err
	}

	// Fail fast: no address, no order.
	address, err := s.customers.ShippingAddress(ctx, in.CustomerID)
	if err != nil {
		return domain.Order{}, fmt.Errorf("shipping address: %w", err)
	}

	ids := make([]string, len(in.Lines))
	for i, l := range in.Lines {
		ids[i] = l.ProductID
	}
	quotes, err := s.inventory.GetProducts(ctx, ids) // one round trip for every line
	if err != nil {
		return domain.Order{}, fmt.Errorf("price products: %w", err)
	}
	items := make([]domain.Item, 0, len(in.Lines))
	for _, l := range in.Lines {
		q, ok := quotes[l.ProductID]
		if !ok {
			return domain.Order{}, fmt.Errorf("%w: %s", domain.ErrProductNotFound, l.ProductID)
		}
		items = append(items, domain.Item{
			ProductID:      q.ID,
			Name:           q.Name,
			Quantity:       l.Quantity,
			UnitPriceCents: q.PriceCents,
		})
	}

	now := s.clock.Now()
	orderID := s.ids.NewID()
	if in.IdempotencyKey != "" {
		orderID = s.ids.IDFor("order", in.CustomerID, in.IdempotencyKey)
	}
	order, err := domain.NewOrder(orderID, in.CustomerID, items, now)
	if err != nil {
		return domain.Order{}, err
	}
	order.ShippingAddress = address

	if code := domain.NormalizeCode(in.CouponCode); code != "" {
		c, err := s.coupons.FindCoupon(ctx, code)
		if err != nil {
			return domain.Order{}, err
		}
		if err := order.ApplyCoupon(c, now); err != nil {
			return domain.Order{}, err
		}
	}

	switch err := s.repo.Create(ctx, order, domain.NewEvent(domain.EventOrderPlaced, order, now)); {
	case errors.Is(err, domain.ErrOrderExists) && in.IdempotencyKey != "":
		// A retry of a request that already succeeded: answer as before.
		// (Nothing was charged twice: the failed Create changed nothing.)
		return s.repo.FindByID(ctx, orderID)
	case err != nil:
		return domain.Order{}, fmt.Errorf("save order: %w", err)
	}
	return order, nil
}

func (s *Service) GetOrder(ctx context.Context, actor domain.Actor, id string) (domain.Order, error) {
	if id == "" {
		return domain.Order{}, fmt.Errorf("%w: id is required", domain.ErrInvalidArgument)
	}
	o, err := s.repo.FindByID(ctx, id)
	if err != nil {
		return domain.Order{}, err
	}
	if !o.VisibleTo(actor) {
		return domain.Order{}, fmt.Errorf("%w: %s", domain.ErrNotFound, id)
	}
	return o, nil
}

// ListOrders returns the actor's own orders. Admins too see only their own
// here: browsing everyone's orders would be a separate, audited use case.
func (s *Service) ListOrders(ctx context.Context, actor domain.Actor, limit int) ([]domain.Order, error) {
	if actor.ID == "" {
		return nil, fmt.Errorf("%w: no customer", domain.ErrInvalidArgument)
	}
	if limit < 1 || limit > port.MaxListLimit {
		limit = port.MaxListLimit
	}
	return s.repo.ListByCustomer(ctx, actor.ID, limit)
}

// CancelOrder marks the order cancelled and records an OrderCancelled event
// carrying the status it left. Each participant undoes its own part when it
// sees the event: inventory releases stock, payment refunds, shipping stops
// the parcel. Allowed until the order has shipped.
func (s *Service) CancelOrder(ctx context.Context, actor domain.Actor, id string) (domain.Order, error) {
	var out domain.Order
	err := s.retryOnConflict(func() error {
		o, err := s.GetOrder(ctx, actor, id)
		if err != nil {
			return err
		}
		now := s.clock.Now()
		prev, err := o.Cancel(now)
		if err != nil {
			return err
		}
		ev := domain.NewEvent(domain.EventOrderCancelled, o, now)
		ev.PreviousStatus = prev
		if err := s.repo.Update(ctx, o, o.ReleasesCoupon(prev), ev); err != nil {
			return err
		}
		o.Version++
		out = o
		return nil
	})
	return out, err
}

// HandleSagaEvent applies a participant's report. The state machine decides
// whether it moves the order; if it does, the order is saved together with
// the event order publishes for its new status (orders.confirmed,
// orders.failed), and a failed order's coupon is given back.
func (s *Service) HandleSagaEvent(ctx context.Context, orderID string, e domain.SagaEvent) (domain.Order, domain.Outcome, error) {
	var (
		order   domain.Order
		outcome domain.Outcome
	)
	err := s.retryOnConflict(func() error {
		o, err := s.repo.FindByID(ctx, orderID)
		if err != nil {
			return err
		}
		prev := o.Status
		now := s.clock.Now()
		if outcome, order = o.Apply(e, now), o; outcome != domain.Applied {
			return nil
		}
		var events []domain.Event
		if typ, ok := domain.EventForStatus(o.Status); ok {
			events = append(events, domain.NewEvent(typ, o, now))
		}
		if err := s.repo.Update(ctx, o, o.ReleasesCoupon(prev), events...); err != nil {
			return err
		}
		order.Version++
		return nil
	})
	return order, outcome, err
}

// retryOnConflict reruns fn (which must reload what it changes) when another
// writer saved the same order in between.
func (s *Service) retryOnConflict(fn func() error) error {
	var err error
	for range conflictRetries {
		if err = fn(); !errors.Is(err, domain.ErrConflict) {
			return err
		}
	}
	return err
}

func (s *Service) CreateCoupon(ctx context.Context, actor domain.Actor, in domain.CouponInput) (domain.Coupon, error) {
	if !actor.Admin {
		return domain.Coupon{}, fmt.Errorf("%w: only admins manage coupons", domain.ErrForbidden)
	}
	c, err := domain.NewCoupon(in, s.clock.Now())
	if err != nil {
		return domain.Coupon{}, err
	}
	if err := s.coupons.CreateCoupon(ctx, c); err != nil {
		return domain.Coupon{}, err
	}
	return c, nil
}

func (s *Service) ListCoupons(ctx context.Context, actor domain.Actor) ([]domain.Coupon, error) {
	if !actor.Admin {
		return nil, fmt.Errorf("%w: only admins manage coupons", domain.ErrForbidden)
	}
	return s.coupons.ListCoupons(ctx)
}
