// Package service implements the inventory use cases on top of the ports.
package service

import (
	"context"
	"fmt"

	"github.com/drew/microservice/internal/inventory/core/domain"
	"github.com/drew/microservice/internal/inventory/core/port"
)

// Service implements port.InventoryService.
type Service struct {
	repo  port.ProductRepository
	ids   port.IDGenerator
	clock port.Clock
}

// Compile-time check that Service satisfies the driving port.
var _ port.InventoryService = (*Service)(nil)

// New wires the service to its driven ports.
func New(repo port.ProductRepository, ids port.IDGenerator, clock port.Clock) *Service {
	return &Service{repo: repo, ids: ids, clock: clock}
}

func (s *Service) CreateProduct(ctx context.Context, in port.CreateProductInput) (domain.Product, error) {
	p, err := domain.NewProduct(s.ids.NewID(), in.Name, in.PriceCents, in.Stock, in.LowStockThreshold)
	if err != nil {
		return domain.Product{}, err
	}
	if err := s.repo.Create(ctx, p); err != nil {
		return domain.Product{}, fmt.Errorf("create product: %w", err)
	}
	return p, nil
}

func (s *Service) GetProduct(ctx context.Context, id string) (domain.Product, error) {
	if id == "" {
		return domain.Product{}, fmt.Errorf("%w: id is required", domain.ErrInvalidArgument)
	}
	return s.repo.FindByID(ctx, id)
}

// MaxBatch caps GetProducts, matching the order line limit.
const MaxBatch = 100

func (s *Service) GetProducts(ctx context.Context, ids []string) ([]domain.Product, error) {
	if len(ids) == 0 || len(ids) > MaxBatch {
		return nil, fmt.Errorf("%w: between 1 and %d ids are required", domain.ErrInvalidArgument, MaxBatch)
	}
	found, err := s.repo.FindMany(ctx, ids)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]domain.Product, len(found))
	for _, p := range found {
		byID[p.ID] = p
	}
	out := make([]domain.Product, len(ids))
	for i, id := range ids {
		p, ok := byID[id]
		if !ok {
			return nil, fmt.Errorf("%w: %s", domain.ErrNotFound, id)
		}
		out[i] = p
	}
	return out, nil
}

func (s *Service) ListProducts(ctx context.Context) ([]domain.Product, error) {
	return s.repo.List(ctx)
}

func (s *Service) ReserveForOrder(ctx context.Context, orderID string, lines []domain.StockLine) (domain.Reservation, bool, error) {
	if orderID == "" {
		return domain.Reservation{}, false, fmt.Errorf("%w: order id is required", domain.ErrInvalidArgument)
	}
	return s.update(ctx, orderID, domain.ProductIDs(lines), func(r *domain.Reservation, products map[string]*domain.Product) (*domain.Reservation, []domain.Event, error) {
		return domain.Reserve(r, orderID, lines, products, s.clock.Now())
	})
}

func (s *Service) ReleaseForOrder(ctx context.Context, orderID string) (domain.Reservation, bool, error) {
	if orderID == "" {
		return domain.Reservation{}, false, fmt.Errorf("%w: order id is required", domain.ErrInvalidArgument)
	}
	// The repository adds the reservation's own products to the lock set.
	return s.update(ctx, orderID, nil, func(r *domain.Reservation, products map[string]*domain.Product) (*domain.Reservation, []domain.Event, error) {
		next, err := domain.Release(r, orderID, products, s.clock.Now())
		return next, nil, err
	})
}

// update runs fn in the repository's unit of work and reports the order's
// reservation afterwards and whether fn changed it.
func (s *Service) update(ctx context.Context, orderID string, ids []string, fn port.ReservationFunc) (domain.Reservation, bool, error) {
	var (
		result  domain.Reservation
		changed bool
	)
	err := s.repo.UpdateForOrder(ctx, orderID, ids, func(r *domain.Reservation, products map[string]*domain.Product) (*domain.Reservation, []domain.Event, error) {
		next, evs, err := fn(r, products)
		switch {
		case err != nil:
			return nil, nil, err
		case next != nil:
			result, changed = *next, true
		case r != nil:
			result = *r
		}
		return next, evs, nil
	})
	return result, changed, err
}
