// Package memory is an in-memory PaymentRepository with an outbox.
package memory

import (
	"context"
	"fmt"
	"sync"

	"github.com/drew/microservice/internal/payment/adapter/eventcodec"
	"github.com/drew/microservice/internal/payment/core/domain"
	"github.com/drew/microservice/internal/payment/core/port"
	"github.com/drew/microservice/internal/pkg/outbox"
)

// Repository keeps payments in a map; events go to the embedded outbox under
// the same lock.
type Repository struct {
	outbox.Memory
	mu       sync.RWMutex
	payments map[string]domain.Payment
}

var (
	_ port.PaymentRepository = (*Repository)(nil)
	_ outbox.Store           = (*Repository)(nil)
)

// New returns an empty repository.
func New() *Repository { return &Repository{payments: map[string]domain.Payment{}} }

func (r *Repository) Insert(ctx context.Context, p domain.Payment, evs ...domain.Event) error {
	msgs, err := eventcodec.EncodeAll(ctx, evs)
	if err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, ok := r.payments[p.OrderID]; ok {
		return fmt.Errorf("%w: payment for order %s exists", domain.ErrConflict, p.OrderID)
	}
	p.Version = 0
	r.payments[p.OrderID] = p
	r.Append(msgs...)
	return nil
}

func (r *Repository) Update(ctx context.Context, p domain.Payment, evs ...domain.Event) error {
	msgs, err := eventcodec.EncodeAll(ctx, evs)
	if err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	stored, ok := r.payments[p.OrderID]
	switch {
	case !ok:
		return fmt.Errorf("%w: order %s", domain.ErrNotFound, p.OrderID)
	case stored.Version != p.Version:
		return fmt.Errorf("%w: order %s", domain.ErrConflict, p.OrderID)
	}
	p.Version++
	r.payments[p.OrderID] = p
	r.Append(msgs...)
	return nil
}

func (r *Repository) FindByOrder(_ context.Context, orderID string) (domain.Payment, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	p, ok := r.payments[orderID]
	if !ok {
		return domain.Payment{}, fmt.Errorf("%w: order %s", domain.ErrNotFound, orderID)
	}
	return p, nil
}
