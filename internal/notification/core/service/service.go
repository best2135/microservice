// Package service implements the notification use cases.
package service

import (
	"context"
	"errors"
	"fmt"

	"github.com/drew/microservice/internal/notification/core/domain"
	"github.com/drew/microservice/internal/notification/core/port"
)

// ListLimit caps how many notifications one request returns.
const ListLimit = 50

// Service implements port.NotificationService.
type Service struct {
	repo       port.NotificationRepository
	recipients port.Recipients
	sender     port.Sender
	clock      port.Clock
}

var _ port.NotificationService = (*Service)(nil)

// New wires the service to its driven ports.
func New(repo port.NotificationRepository, recipients port.Recipients, sender port.Sender, clock port.Clock) *Service {
	return &Service{repo: repo, recipients: recipients, sender: sender, clock: clock}
}

// HandleEvent is idempotent per event ID: check, look up, send, record.
//
// Recording after sending means a crash between the two re-sends on retry
// (the customer may get the same email twice) but never loses one. That's
// the usual trade-off for side effects outside the database: at-least-once.
func (s *Service) HandleEvent(ctx context.Context, ev domain.Event) (bool, error) {
	done, err := s.repo.Exists(ctx, ev.ID)
	if err != nil {
		return false, fmt.Errorf("check notification %s: %w", ev.ID, err)
	}
	if done {
		return false, nil
	}

	var to domain.Recipient
	if ev.CustomerID != "" {
		to, err = s.recipients.Lookup(ctx, ev.CustomerID)
		if err != nil && !errors.Is(err, domain.ErrNoRecipient) {
			return false, fmt.Errorf("look up %s: %w", ev.CustomerID, err) // customer service down: retry
		}
	}
	n, err := domain.NewNotification(ev, to, s.clock.Now())
	if err != nil {
		return false, err
	}
	if n.Email != "" || n.Audience == domain.AudienceAdmins {
		if err := s.sender.Send(ctx, n); err != nil {
			return false, fmt.Errorf("send notification %s: %w", n.ID, err)
		}
	}
	if err := s.repo.Save(ctx, n); err != nil {
		return false, fmt.Errorf("record notification %s: %w", n.ID, err)
	}
	return true, nil
}

func (s *Service) ListNotifications(ctx context.Context, actor domain.Actor, customerID string) ([]domain.Notification, error) {
	if customerID == "" {
		customerID = actor.ID
	}
	if customerID != actor.ID && !actor.Admin {
		return nil, fmt.Errorf("%w: only admins may read another customer's notifications", domain.ErrForbidden)
	}
	return s.repo.ListByCustomer(ctx, customerID, ListLimit)
}

func (s *Service) ListAdminAlerts(ctx context.Context, actor domain.Actor) ([]domain.Notification, error) {
	if !actor.Admin {
		return nil, fmt.Errorf("%w: admin alerts are for admins", domain.ErrForbidden)
	}
	return s.repo.ListByAudience(ctx, domain.AudienceAdmins, ListLimit)
}
