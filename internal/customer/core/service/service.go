// Package service implements the customer use cases.
package service

import (
	"context"
	"errors"
	"fmt"

	"github.com/drew/microservice/internal/customer/core/domain"
	"github.com/drew/microservice/internal/customer/core/port"
)

// Service implements port.CustomerService.
type Service struct {
	repo  port.CustomerRepository
	clock port.Clock
}

var _ port.CustomerService = (*Service)(nil)

// New wires the service to its driven ports.
func New(repo port.CustomerRepository, clock port.Clock) *Service {
	return &Service{repo: repo, clock: clock}
}

func (s *Service) Get(ctx context.Context, actor domain.Actor, id string) (domain.Customer, error) {
	if !actor.Admin && actor.ID != id {
		return domain.Customer{}, fmt.Errorf("%w: you may only read your own profile", domain.ErrForbidden)
	}
	return s.Lookup(ctx, id)
}

func (s *Service) Lookup(ctx context.Context, id string) (domain.Customer, error) {
	if id == "" {
		return domain.Customer{}, fmt.Errorf("%w: id is required", domain.ErrInvalidArgument)
	}
	return s.repo.FindByID(ctx, id)
}

func (s *Service) UpdateProfile(ctx context.Context, actor domain.Actor, p domain.Profile) (domain.Customer, error) {
	if actor.ID == "" {
		return domain.Customer{}, fmt.Errorf("%w: no caller", domain.ErrForbidden)
	}
	p, err := p.Normalize()
	if err != nil {
		return domain.Customer{}, err
	}
	now := s.clock.Now()
	c := domain.Customer{ID: actor.ID, Name: p.Name, Email: p.Email, ShippingAddress: p.ShippingAddress, CreatedAt: now, UpdatedAt: now}

	switch existing, err := s.repo.FindByID(ctx, actor.ID); {
	case err == nil:
		c.CreatedAt = existing.CreatedAt
	case !errors.Is(err, domain.ErrNotFound):
		return domain.Customer{}, fmt.Errorf("load customer: %w", err)
	}
	if err := s.repo.Save(ctx, c); err != nil {
		return domain.Customer{}, fmt.Errorf("save customer: %w", err)
	}
	return c, nil
}
