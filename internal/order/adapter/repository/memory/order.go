// Package memory is an in-memory, concurrency-safe order repository (orders,
// coupons, outbox) for tests and running without a database.
package memory

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"sync"

	"github.com/drew/microservice/internal/order/adapter/eventcodec"
	"github.com/drew/microservice/internal/order/core/domain"
	"github.com/drew/microservice/internal/order/core/port"
	"github.com/drew/microservice/internal/pkg/outbox"
)

// OrderRepository keeps everything in maps under one mutex, so each method
// is as atomic as a database transaction.
type OrderRepository struct {
	outbox.Memory
	mu      sync.RWMutex
	orders  map[string]domain.Order
	coupons map[string]domain.Coupon
}

var (
	_ port.OrderRepository  = (*OrderRepository)(nil)
	_ port.CouponRepository = (*OrderRepository)(nil)
	_ outbox.Store          = (*OrderRepository)(nil)
)

// NewOrderRepository returns an empty repository.
func NewOrderRepository() *OrderRepository {
	return &OrderRepository{orders: make(map[string]domain.Order), coupons: make(map[string]domain.Coupon)}
}

func encode(ctx context.Context, evs []domain.Event) ([]outbox.Message, error) {
	msgs := make([]outbox.Message, 0, len(evs))
	for _, ev := range evs {
		m, err := eventcodec.Encode(ctx, ev)
		if err != nil {
			return nil, err
		}
		msgs = append(msgs, m)
	}
	return msgs, nil
}

func (r *OrderRepository) Create(ctx context.Context, o domain.Order, evs ...domain.Event) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	msgs, err := encode(ctx, evs)
	if err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.orders[o.ID]; ok {
		return fmt.Errorf("%w: %s", domain.ErrOrderExists, o.ID)
	}
	if code := o.Discount.CouponCode; code != "" {
		c, ok := r.coupons[code]
		switch {
		case !ok:
			return fmt.Errorf("%w: unknown code %s", domain.ErrCouponInvalid, code)
		case c.Redemptions >= c.MaxRedemptions:
			return fmt.Errorf("%w: %s", domain.ErrCouponExhausted, code)
		}
		c.Redemptions++
		r.coupons[code] = c
	}
	o.Items = slices.Clone(o.Items)
	r.orders[o.ID] = o
	r.Append(msgs...)
	return nil
}

func (r *OrderRepository) Update(ctx context.Context, o domain.Order, releaseCoupon bool, evs ...domain.Event) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	msgs, err := encode(ctx, evs)
	if err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	stored, ok := r.orders[o.ID]
	switch {
	case !ok:
		return fmt.Errorf("%w: %s", domain.ErrNotFound, o.ID)
	case stored.Version != o.Version:
		return fmt.Errorf("%w: %s (version %d, stored %d)", domain.ErrConflict, o.ID, o.Version, stored.Version)
	}
	// Only the mutable fields change, as in the SQL adapter.
	stored.Status, stored.FailureReason, stored.UpdatedAt = o.Status, o.FailureReason, o.UpdatedAt
	stored.Version++
	r.orders[o.ID] = stored
	if code := stored.Discount.CouponCode; releaseCoupon && code != "" {
		if c, ok := r.coupons[code]; ok && c.Redemptions > 0 {
			c.Redemptions--
			r.coupons[code] = c
		}
	}
	r.Append(msgs...)
	return nil
}

func (r *OrderRepository) FindByID(_ context.Context, id string) (domain.Order, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	o, ok := r.orders[id]
	if !ok {
		return domain.Order{}, fmt.Errorf("%w: %s", domain.ErrNotFound, id)
	}
	o.Items = slices.Clone(o.Items)
	return o, nil
}

func (r *OrderRepository) ListByCustomer(_ context.Context, customerID string, limit int) ([]domain.Order, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var out []domain.Order
	for _, o := range r.orders {
		if o.CustomerID == customerID {
			o.Items = slices.Clone(o.Items)
			out = append(out, o)
		}
	}
	slices.SortFunc(out, func(a, b domain.Order) int {
		if c := b.CreatedAt.Compare(a.CreatedAt); c != 0 {
			return c
		}
		return cmp.Compare(b.ID, a.ID)
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (r *OrderRepository) CreateCoupon(_ context.Context, c domain.Coupon) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.coupons[c.Code]; ok {
		return fmt.Errorf("%w: %s", domain.ErrCouponExists, c.Code)
	}
	r.coupons[c.Code] = c
	return nil
}

func (r *OrderRepository) FindCoupon(_ context.Context, code string) (domain.Coupon, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	c, ok := r.coupons[code]
	if !ok {
		return domain.Coupon{}, fmt.Errorf("%w: unknown code %s", domain.ErrCouponInvalid, code)
	}
	return c, nil
}

func (r *OrderRepository) ListCoupons(context.Context) ([]domain.Coupon, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return slices.SortedFunc(maps.Values(r.coupons), func(a, b domain.Coupon) int { return cmp.Compare(a.Code, b.Code) }), nil
}
