// Package memory is an in-memory ShipmentRepository with an outbox.
package memory

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"

	"github.com/drew/microservice/internal/pkg/outbox"
	"github.com/drew/microservice/internal/shipping/adapter/eventcodec"
	"github.com/drew/microservice/internal/shipping/core/domain"
	"github.com/drew/microservice/internal/shipping/core/port"
)

// Repository keeps shipments in a map under one mutex.
type Repository struct {
	outbox.Memory
	mu        sync.Mutex
	shipments map[string]domain.Shipment
	traces    map[string]map[string]string // trace context at activation, for the courier
}

var (
	_ port.ShipmentRepository = (*Repository)(nil)
	_ outbox.Store            = (*Repository)(nil)
)

// New returns an empty repository.
func New() *Repository {
	return &Repository{shipments: map[string]domain.Shipment{}, traces: map[string]map[string]string{}}
}

func (r *Repository) Insert(ctx context.Context, s domain.Shipment, evs ...domain.Event) error {
	msgs, err := eventcodec.EncodeAll(ctx, evs)
	if err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.shipments[s.OrderID]; ok {
		return fmt.Errorf("%w: shipment for order %s exists", domain.ErrConflict, s.OrderID)
	}
	s.Version = 0
	r.shipments[s.OrderID] = s
	r.Append(msgs...)
	return nil
}

func (r *Repository) Update(ctx context.Context, s domain.Shipment, evs ...domain.Event) error {
	msgs, err := eventcodec.EncodeAll(ctx, evs)
	if err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	stored, ok := r.shipments[s.OrderID]
	switch {
	case !ok:
		return fmt.Errorf("%w: order %s", domain.ErrNotFound, s.OrderID)
	case stored.Version != s.Version:
		return fmt.Errorf("%w: order %s", domain.ErrConflict, s.OrderID)
	}
	s.Version++
	r.shipments[s.OrderID] = s
	if s.Status == domain.StatusPacking {
		h := map[string]string{}
		otel.GetTextMapPropagator().Inject(ctx, propagation.MapCarrier(h))
		r.traces[s.OrderID] = h
	}
	r.Append(msgs...)
	return nil
}

func (r *Repository) FindByOrder(_ context.Context, orderID string) (domain.Shipment, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.shipments[orderID]
	if !ok {
		return domain.Shipment{}, fmt.Errorf("%w: order %s", domain.ErrNotFound, orderID)
	}
	return s, nil
}

func (r *Repository) ClaimDue(ctx context.Context, now time.Time, limit int, fn func(*domain.Shipment) *domain.Event) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	due := slices.SortedFunc(maps.Values(r.shipments), func(a, b domain.Shipment) int { return cmp.Compare(a.NextStepAt.UnixNano(), b.NextStepAt.UnixNano()) })
	n := 0
	for _, s := range due {
		if n == limit {
			break
		}
		if s.NextStepAt.IsZero() || s.NextStepAt.After(now) {
			continue
		}
		ev := fn(&s)
		var evs []domain.Event
		if ev != nil {
			evs = append(evs, *ev)
		}
		evCtx := otel.GetTextMapPropagator().Extract(ctx, propagation.MapCarrier(r.traces[s.OrderID]))
		msgs, err := eventcodec.EncodeAll(evCtx, evs)
		if err != nil {
			return n, err
		}
		s.Version++
		r.shipments[s.OrderID] = s
		r.Append(msgs...)
		n++
	}
	return n, nil
}
