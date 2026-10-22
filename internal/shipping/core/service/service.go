// Package service implements the shipping use cases.
package service

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/drew/microservice/internal/shipping/core/domain"
	"github.com/drew/microservice/internal/shipping/core/port"
)

const (
	conflictRetries = 3
	claimBatch      = 50
)

// Service implements port.ShippingService.
type Service struct {
	repo     port.ShipmentRepository
	tracking port.TrackingNumbers
	clock    port.Clock
	step     time.Duration // how long each courier step takes
}

var _ port.ShippingService = (*Service)(nil)

// New wires the service. step is the simulated time between courier steps.
func New(repo port.ShipmentRepository, tracking port.TrackingNumbers, clock port.Clock, step time.Duration) *Service {
	return &Service{repo: repo, tracking: tracking, clock: clock, step: step}
}

func (s *Service) RecordPending(ctx context.Context, orderID, customerID string, a domain.Address) (domain.Shipment, error) {
	sh, err := domain.NewPending(orderID, customerID, a, s.clock.Now())
	if err != nil {
		return domain.Shipment{}, err
	}
	switch err := s.repo.Insert(ctx, sh); {
	case errors.Is(err, domain.ErrConflict):
		return s.repo.FindByOrder(ctx, orderID) // known already, or tombstoned
	case err != nil:
		return domain.Shipment{}, err
	}
	return sh, nil
}

func (s *Service) Activate(ctx context.Context, orderID string) (domain.Shipment, error) {
	sh, err := s.update(ctx, orderID, func(sh *domain.Shipment) bool { return sh.Activate(s.clock.Now(), s.step) })
	if errors.Is(err, domain.ErrNotFound) {
		return domain.Shipment{}, fmt.Errorf("%w: order %s", domain.ErrUnknownOrder, orderID)
	}
	return sh, err
}

func (s *Service) Cancel(ctx context.Context, orderID string) (domain.Shipment, error) {
	if orderID == "" {
		return domain.Shipment{}, fmt.Errorf("%w: order id is required", domain.ErrInvalidArgument)
	}
	if _, err := s.repo.FindByOrder(ctx, orderID); errors.Is(err, domain.ErrNotFound) {
		t := domain.Tombstone(orderID, s.clock.Now())
		if err := s.repo.Insert(ctx, t); !errors.Is(err, domain.ErrConflict) {
			return t, err
		}
	}
	return s.update(ctx, orderID, func(sh *domain.Shipment) bool { return sh.Cancel(s.clock.Now()) })
}

// AdvanceDue runs one courier round.
func (s *Service) AdvanceDue(ctx context.Context) (int, error) {
	now := s.clock.Now()
	return s.repo.ClaimDue(ctx, now, claimBatch, func(sh *domain.Shipment) *domain.Event {
		typ, moved := sh.Advance(now, s.step, s.tracking.NewTrackingNumber())
		if !moved {
			return nil
		}
		ev := domain.NewEvent(typ, *sh, now)
		return &ev
	})
}

func (s *Service) Get(ctx context.Context, actor domain.Actor, orderID string) (domain.Shipment, error) {
	sh, err := s.repo.FindByOrder(ctx, orderID)
	if err != nil {
		return domain.Shipment{}, err
	}
	if !sh.VisibleTo(actor.ID, actor.Admin) {
		return domain.Shipment{}, fmt.Errorf("%w: order %s", domain.ErrNotFound, orderID)
	}
	return sh, nil
}

// update loads, applies change and saves with optimistic locking, retrying
// on conflict (e.g. the courier moved the parcel at the same moment).
func (s *Service) update(ctx context.Context, orderID string, change func(*domain.Shipment) bool) (domain.Shipment, error) {
	var err error
	for range conflictRetries {
		var sh domain.Shipment
		if sh, err = s.repo.FindByOrder(ctx, orderID); err != nil {
			return domain.Shipment{}, err
		}
		if !change(&sh) {
			return sh, nil
		}
		if err = s.repo.Update(ctx, sh); errors.Is(err, domain.ErrConflict) {
			continue
		} else if err != nil {
			return domain.Shipment{}, err
		}
		sh.Version++
		return sh, nil
	}
	return domain.Shipment{}, err
}
