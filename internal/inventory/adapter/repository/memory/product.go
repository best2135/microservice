// Package memory is an in-memory, concurrency-safe inventory repository
// (products, reservations, outbox).
package memory

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"sync"

	"github.com/drew/microservice/internal/inventory/adapter/eventcodec"
	"github.com/drew/microservice/internal/inventory/core/domain"
	"github.com/drew/microservice/internal/inventory/core/port"
	"github.com/drew/microservice/internal/pkg/outbox"
)

// ProductRepository keeps everything in maps under one mutex, so each method
// is as atomic as a database transaction.
type ProductRepository struct {
	outbox.Memory
	mu           sync.RWMutex
	products     map[string]domain.Product
	reservations map[string]domain.Reservation
}

var (
	_ port.ProductRepository = (*ProductRepository)(nil)
	_ outbox.Store           = (*ProductRepository)(nil)
)

// NewProductRepository returns a repository pre-loaded with seed products.
func NewProductRepository(seed ...domain.Product) *ProductRepository {
	r := &ProductRepository{products: make(map[string]domain.Product, len(seed)), reservations: map[string]domain.Reservation{}}
	for _, p := range seed {
		r.products[p.ID] = p
	}
	return r
}

func (r *ProductRepository) Create(_ context.Context, p domain.Product) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.products[p.ID]; ok {
		return fmt.Errorf("%w: %s", domain.ErrAlreadyExists, p.ID)
	}
	r.products[p.ID] = p
	return nil
}

func (r *ProductRepository) FindByID(_ context.Context, id string) (domain.Product, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	p, ok := r.products[id]
	if !ok {
		return domain.Product{}, fmt.Errorf("%w: %s", domain.ErrNotFound, id)
	}
	return p, nil
}

func (r *ProductRepository) FindMany(_ context.Context, ids []string) ([]domain.Product, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]domain.Product, 0, len(ids))
	for _, id := range ids {
		if p, ok := r.products[id]; ok {
			out = append(out, p)
		}
	}
	return out, nil
}

// List returns products sorted by name, then ID, for stable output.
func (r *ProductRepository) List(_ context.Context) ([]domain.Product, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return slices.SortedFunc(maps.Values(r.products), func(a, b domain.Product) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.ID, b.ID))
	}), nil
}

// UpdateForOrder hands fn copies and commits them only on success, which
// gives all-or-nothing semantics under the single write lock.
func (r *ProductRepository) UpdateForOrder(ctx context.Context, orderID string, ids []string, fn port.ReservationFunc) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}

	var existing *domain.Reservation
	if res, ok := r.reservations[orderID]; ok {
		res.Lines = slices.Clone(res.Lines)
		existing = &res
		for _, l := range res.Lines {
			ids = append(ids, l.ProductID)
		}
	}
	working := make(map[string]*domain.Product, len(ids))
	for _, id := range ids {
		if p, ok := r.products[id]; ok {
			working[id] = &p
		}
	}

	next, evs, err := fn(existing, working)
	if err != nil || next == nil {
		return err
	}
	msgs, err := eventcodec.EncodeAll(ctx, evs)
	if err != nil {
		return err
	}
	for id, p := range working {
		r.products[id] = *p
	}
	saved := *next
	saved.Lines = slices.Clone(next.Lines)
	r.reservations[orderID] = saved
	r.Append(msgs...)
	return nil
}

func (r *ProductRepository) FindReservation(_ context.Context, orderID string) (domain.Reservation, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	res, ok := r.reservations[orderID]
	if !ok {
		return domain.Reservation{}, fmt.Errorf("%w: no reservation for order %s", domain.ErrNotFound, orderID)
	}
	res.Lines = slices.Clone(res.Lines)
	return res, nil
}
