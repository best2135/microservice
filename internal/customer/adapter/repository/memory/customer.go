// Package memory is an in-memory CustomerRepository.
package memory

import (
	"context"
	"fmt"
	"sync"

	"github.com/drew/microservice/internal/customer/core/domain"
	"github.com/drew/microservice/internal/customer/core/port"
)

// Repository keeps profiles in a map.
type Repository struct {
	mu        sync.RWMutex
	customers map[string]domain.Customer
}

var _ port.CustomerRepository = (*Repository)(nil)

// New returns an empty repository.
func New() *Repository { return &Repository{customers: make(map[string]domain.Customer)} }

func (r *Repository) FindByID(ctx context.Context, id string) (domain.Customer, error) {
	if err := ctx.Err(); err != nil {
		return domain.Customer{}, err
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	c, ok := r.customers[id]
	if !ok {
		return domain.Customer{}, fmt.Errorf("%w: %s", domain.ErrNotFound, id)
	}
	return clone(c), nil
}

func (r *Repository) Save(ctx context.Context, c domain.Customer) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if old, ok := r.customers[c.ID]; ok {
		c.CreatedAt = old.CreatedAt
	}
	r.customers[c.ID] = clone(c)
	return nil
}

// clone copies the address so callers can't change stored data through it.
func clone(c domain.Customer) domain.Customer {
	if c.ShippingAddress != nil {
		a := *c.ShippingAddress
		c.ShippingAddress = &a
	}
	return c
}
