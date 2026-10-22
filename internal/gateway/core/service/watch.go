// Package service holds the gateway's own use cases. Most requests are plain
// pass-throughs to the services; watching an order live is the one with real
// logic, so it lives here, away from WebSockets and NATS.
package service

import (
	"context"
	"errors"
	"time"

	"github.com/drew/microservice/internal/gateway/core/domain"
	"github.com/drew/microservice/internal/gateway/core/port"
)

// WatchConfig tunes Watcher. Zero values get the defaults.
type WatchConfig struct {
	// Settle is how long after an event the order is read a second time. An
	// event can reach the gateway before the order service has applied it
	// (shipments.shipped arrives, the order still says CONFIRMED), and some
	// transitions publish no order event of their own; the second read
	// catches up with both.
	Settle time.Duration
	// Resync is how often a live order is re-read with no event at all, so
	// a missed event (a NATS outage, no NATS configured) only delays an
	// update. Finished orders are not polled; their late changes (a refund
	// after a cancel) still arrive by event.
	Resync time.Duration
	// MaxDuration ends a watch however busy it is; clients resubscribe.
	MaxDuration time.Duration
}

func (c WatchConfig) withDefaults() WatchConfig {
	if c.Settle <= 0 {
		c.Settle = 500 * time.Millisecond
	}
	if c.Resync <= 0 {
		c.Resync = 5 * time.Second
	}
	if c.MaxDuration <= 0 {
		c.MaxDuration = 30 * time.Minute
	}
	return c
}

// Watcher streams an order to a client as it moves through the saga.
type Watcher struct {
	shop    port.Shop
	changes port.Changes
	cfg     WatchConfig
}

func NewWatcher(shop port.Shop, changes port.Changes, cfg WatchConfig) *Watcher {
	return &Watcher{shop: shop, changes: changes, cfg: cfg.withDefaults()}
}

// Watch reads the order as the caller (so someone else's order is
// domain.ErrNotFound, decided by the order service) and then sends it again
// every time what the caller can see changes: the order's status, or its
// payment's or shipment's. The first value is the current state.
//
// The channel closes when ctx ends, MaxDuration passes, or the order can no
// longer be read as the caller (token expired). Transient read failures are
// retried on the next signal or resync.
func (w *Watcher) Watch(ctx context.Context, orderID string) (<-chan domain.Order, error) {
	// Subscribe before the first read: a change between the two then still
	// produces a signal instead of being lost.
	signals, stop := w.changes.Subscribe(orderID)
	first, err := w.read(ctx, orderID)
	if err != nil {
		stop()
		return nil, err
	}

	out := make(chan domain.Order, 1)
	out <- first.order
	go func() {
		defer close(out)
		defer stop()
		ctx, cancel := context.WithTimeout(ctx, w.cfg.MaxDuration)
		defer cancel()

		last := first
		resync := time.NewTicker(w.cfg.Resync)
		defer resync.Stop()
		var settle <-chan time.Time

		for {
			select {
			case <-ctx.Done():
				return
			case <-signals:
				settle = time.After(w.cfg.Settle)
			case <-settle:
				settle = nil
			case <-resync.C:
				if last.order.Status.Terminal() {
					continue
				}
			}
			s, err := w.read(ctx, orderID)
			switch {
			case errors.Is(err, domain.ErrNotFound), errors.Is(err, domain.ErrUnauthenticated):
				return
			case err != nil:
				continue
			case s.same(last):
				continue
			}
			select {
			case out <- s.order:
				last = s
			case <-ctx.Done():
				return
			}
		}
	}()
	return out, nil
}

// snapshot is what a client can see change.
type snapshot struct {
	order    domain.Order
	payment  domain.PaymentStatus
	shipment domain.ShipmentStatus
}

func (s snapshot) same(o snapshot) bool {
	return s.order.Status == o.order.Status && s.order.UpdatedAt.Equal(o.order.UpdatedAt) &&
		s.payment == o.payment && s.shipment == o.shipment
}

// read loads the order and the state of its payment and shipment, which
// don't exist until those services have seen the order.
func (w *Watcher) read(ctx context.Context, orderID string) (snapshot, error) {
	o, err := w.shop.Order(ctx, orderID)
	if err != nil {
		return snapshot{}, err
	}
	s := snapshot{order: o}
	switch p, err := w.shop.Payment(ctx, orderID); {
	case err == nil:
		s.payment = p.Status
	case !errors.Is(err, domain.ErrNotFound):
		return snapshot{}, err
	}
	switch sh, err := w.shop.Shipment(ctx, orderID); {
	case err == nil:
		s.shipment = sh.Status
	case !errors.Is(err, domain.ErrNotFound):
		return snapshot{}, err
	}
	return s, nil
}
