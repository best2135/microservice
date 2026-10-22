// Package memory is an in-memory CartRepository with an outbox.
package memory

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/drew/microservice/internal/cart/adapter/eventcodec"
	"github.com/drew/microservice/internal/cart/core/domain"
	"github.com/drew/microservice/internal/cart/core/port"
	"github.com/drew/microservice/internal/pkg/outbox"
)

// Repository keeps carts in a map under one mutex.
type Repository struct {
	outbox.Memory
	mu    sync.Mutex
	carts map[string]domain.Cart
}

var (
	_ port.CartRepository = (*Repository)(nil)
	_ outbox.Store        = (*Repository)(nil)
)

// New returns an empty repository.
func New() *Repository { return &Repository{carts: map[string]domain.Cart{}} }

func (r *Repository) Find(_ context.Context, customerID string) (domain.Cart, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c, ok := r.carts[customerID]
	if !ok {
		return domain.Cart{}, fmt.Errorf("%w: %s", domain.ErrNotFound, customerID)
	}
	c.Items = slices.Clone(c.Items)
	return c, nil
}

func (r *Repository) Save(ctx context.Context, c domain.Cart) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	stored, exists := r.carts[c.CustomerID]
	switch {
	case !exists && c.Version != 0, exists && stored.Version != c.Version:
		return fmt.Errorf("%w: cart of %s", domain.ErrConflict, c.CustomerID)
	}
	c.Version++
	c.Items = slices.Clone(c.Items)
	r.carts[c.CustomerID] = c
	return nil
}

func (r *Repository) Delete(_ context.Context, customerID string, version int) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	stored, ok := r.carts[customerID]
	switch {
	case !ok:
		return fmt.Errorf("%w: %s", domain.ErrNotFound, customerID)
	case stored.Version != version:
		return fmt.Errorf("%w: cart of %s", domain.ErrConflict, customerID)
	}
	delete(r.carts, customerID)
	return nil
}

func (r *Repository) ExpireIdle(ctx context.Context, cutoff time.Time, limit int, event func(domain.Cart) domain.Event) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	idle := slices.SortedFunc(maps.Values(r.carts), func(a, b domain.Cart) int { return cmp.Compare(a.UpdatedAt.UnixNano(), b.UpdatedAt.UnixNano()) })
	n := 0
	for _, c := range idle {
		if n == limit || !c.UpdatedAt.Before(cutoff) {
			break
		}
		m, err := eventcodec.Encode(ctx, event(c))
		if err != nil {
			return n, err
		}
		delete(r.carts, c.CustomerID)
		r.Append(m)
		n++
	}
	return n, nil
}
