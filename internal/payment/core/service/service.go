// Package service implements the payment use cases.
package service

import (
	"context"
	"errors"
	"fmt"

	"github.com/drew/microservice/internal/payment/core/domain"
	"github.com/drew/microservice/internal/payment/core/port"
)

const conflictRetries = 3

// Service implements port.PaymentService.
type Service struct {
	repo     port.PaymentRepository
	provider port.PaymentProvider
	clock    port.Clock
}

var _ port.PaymentService = (*Service)(nil)

// New wires the service to its driven ports.
func New(repo port.PaymentRepository, provider port.PaymentProvider, clock port.Clock) *Service {
	return &Service{repo: repo, provider: provider, clock: clock}
}

// RecordIntent stores the amount to charge. Repeats, and an intent arriving
// after a cancellation tombstone, change nothing.
func (s *Service) RecordIntent(ctx context.Context, orderID, customerID string, amountCents int64) (domain.Payment, error) {
	p, err := domain.NewIntent(orderID, customerID, amountCents, s.clock.Now())
	if err != nil {
		return domain.Payment{}, err
	}
	switch err := s.repo.Insert(ctx, p); {
	case errors.Is(err, domain.ErrConflict):
		return s.repo.FindByOrder(ctx, orderID) // already known: idempotent
	case err != nil:
		return domain.Payment{}, err
	}
	return p, nil
}

// Charge takes the money once stock is reserved.
//
// The provider call happens outside any database transaction (never hold
// locks across a network call). That's safe because the provider is
// idempotent per order ID: if we crash after charging but before saving, the
// retry charges "again" with the same key and just gets the same result.
// If a cancellation landed while we were charging, our save conflicts, we
// see CANCELLED, and we refund at once.
func (s *Service) Charge(ctx context.Context, orderID string) (domain.Payment, error) {
	p, err := s.repo.FindByOrder(ctx, orderID)
	switch {
	case errors.Is(err, domain.ErrNotFound):
		return domain.Payment{}, fmt.Errorf("%w: order %s", domain.ErrIntentUnknown, orderID)
	case err != nil:
		return domain.Payment{}, err
	case p.Status != domain.StatusAwaitingStock:
		return p, nil // charged, declined or cancelled already
	}

	ref, chargeErr := s.provider.Charge(ctx, orderID, p.CustomerID, p.AmountCents)
	now := s.clock.Now()
	var ev domain.Event
	switch {
	case errors.Is(chargeErr, domain.ErrDeclined):
		p.Status, p.FailureReason, p.UpdatedAt = domain.StatusDeclined, chargeErr.Error(), now
		ev = domain.NewEvent(domain.EventFailed, p, now)
	case chargeErr != nil:
		return domain.Payment{}, fmt.Errorf("charge order %s: %w", orderID, chargeErr) // transient: retry
	default:
		p.Status, p.ProviderRef, p.UpdatedAt = domain.StatusCharged, ref, now
		ev = domain.NewEvent(domain.EventSucceeded, p, now)
	}

	switch err := s.repo.Update(ctx, p, ev); {
	case errors.Is(err, domain.ErrConflict):
		// Someone else moved the payment while we were at the provider; the
		// only writer that can do that is a cancellation.
		if chargeErr == nil {
			return s.refundLateCharge(ctx, orderID, ref)
		}
		return s.repo.FindByOrder(ctx, orderID)
	case err != nil:
		return domain.Payment{}, err
	}
	p.Version++
	return p, nil
}

// refundLateCharge undoes a charge that raced a cancellation.
func (s *Service) refundLateCharge(ctx context.Context, orderID, ref string) (domain.Payment, error) {
	return s.retry(ctx, orderID, func(p *domain.Payment) ([]domain.Event, error) {
		if p.Status != domain.StatusCancelled {
			return nil, nil
		}
		if err := s.provider.Refund(ctx, orderID, ref, p.AmountCents); err != nil {
			return nil, err
		}
		now := s.clock.Now()
		p.Status, p.ProviderRef, p.UpdatedAt = domain.StatusRefunded, ref, now
		return []domain.Event{domain.NewEvent(domain.EventRefunded, *p, now)}, nil
	})
}

// Cancel undoes the order's payment, whatever stage it reached.
func (s *Service) Cancel(ctx context.Context, orderID string) (domain.Payment, error) {
	if orderID == "" {
		return domain.Payment{}, fmt.Errorf("%w: order id is required", domain.ErrInvalidArgument)
	}
	if _, err := s.repo.FindByOrder(ctx, orderID); errors.Is(err, domain.ErrNotFound) {
		// The cancel overtook orders.placed: leave a tombstone.
		t := domain.Tombstone(orderID, s.clock.Now())
		if err := s.repo.Insert(ctx, t); !errors.Is(err, domain.ErrConflict) {
			return t, err
		}
		// The intent arrived in the meantime: fall through and cancel it.
	}
	return s.retry(ctx, orderID, func(p *domain.Payment) ([]domain.Event, error) {
		now := s.clock.Now()
		switch p.Status {
		case domain.StatusAwaitingStock:
			p.Status, p.UpdatedAt = domain.StatusCancelled, now
			return nil, nil
		case domain.StatusCharged:
			if err := s.provider.Refund(ctx, orderID, p.ProviderRef, p.AmountCents); err != nil {
				return nil, fmt.Errorf("refund order %s: %w", orderID, err)
			}
			p.Status, p.UpdatedAt = domain.StatusRefunded, now
			return []domain.Event{domain.NewEvent(domain.EventRefunded, *p, now)}, nil
		}
		return nil, nil // declined, refunded, cancelled: nothing to undo
	})
}

// retry loads the payment, lets fn change it, and saves it with optimistic
// locking. fn returning no change (status unchanged) saves nothing.
func (s *Service) retry(ctx context.Context, orderID string, fn func(*domain.Payment) ([]domain.Event, error)) (domain.Payment, error) {
	var err error
	for range conflictRetries {
		var p domain.Payment
		if p, err = s.repo.FindByOrder(ctx, orderID); err != nil {
			return domain.Payment{}, err
		}
		before := p.Status
		evs, ferr := fn(&p)
		if ferr != nil {
			return domain.Payment{}, ferr
		}
		if p.Status == before {
			return p, nil
		}
		if err = s.repo.Update(ctx, p, evs...); errors.Is(err, domain.ErrConflict) {
			continue
		} else if err != nil {
			return domain.Payment{}, err
		}
		p.Version++
		return p, nil
	}
	return domain.Payment{}, err
}

func (s *Service) Get(ctx context.Context, actor domain.Actor, orderID string) (domain.Payment, error) {
	p, err := s.repo.FindByOrder(ctx, orderID)
	if err != nil {
		return domain.Payment{}, err
	}
	if !p.VisibleTo(actor.ID, actor.Admin) {
		return domain.Payment{}, fmt.Errorf("%w: order %s", domain.ErrNotFound, orderID)
	}
	return p, nil
}
