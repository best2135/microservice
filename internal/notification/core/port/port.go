// Package port declares the boundaries of the notification hexagon.
//
//	             driving side                          driven side
//	NATS consumers ──▶ NotificationService ──▶ [ core ] ──▶ NotificationRepository ◀── memory / postgres
//	HTTP handler   ──▶                                  ──▶ Recipients ◀── customer gRPC (name, email)
//	                                                    ──▶ Sender     ◀── log sender (email stand-in)
//	                                                    ──▶ Clock
package port

import (
	"context"
	"time"

	"github.com/drew/microservice/internal/notification/core/domain"
)

// NotificationService is the driving port.
type NotificationService interface {
	// HandleEvent notifies whoever ev concerns. A repeated event is skipped
	// and reported as sent == false.
	HandleEvent(ctx context.Context, ev domain.Event) (sent bool, err error)
	// ListNotifications returns a customer's notifications, newest first.
	// An empty customerID means the actor's own; only admins may ask for
	// someone else's.
	ListNotifications(ctx context.Context, actor domain.Actor, customerID string) ([]domain.Notification, error)
	// ListAdminAlerts returns alerts for the admins (low stock). Admins only.
	ListAdminAlerts(ctx context.Context, actor domain.Actor) ([]domain.Notification, error)
}

// NotificationRepository stores sent notifications.
type NotificationRepository interface {
	Exists(ctx context.Context, id string) (bool, error)
	// Save stores n. Saving an ID that already exists changes nothing.
	Save(ctx context.Context, n domain.Notification) error
	// ListByCustomer returns at most limit customer notifications, newest first.
	ListByCustomer(ctx context.Context, customerID string, limit int) ([]domain.Notification, error)
	// ListByAudience returns at most limit notifications for audience, newest first.
	ListByAudience(ctx context.Context, audience domain.Audience, limit int) ([]domain.Notification, error)
}

// Recipients looks customers up. domain.ErrNoRecipient if there is no
// profile; any other error is transient (retry).
type Recipients interface {
	Lookup(ctx context.Context, customerID string) (domain.Recipient, error)
}

// Sender delivers a notification (email, SMS, push...).
type Sender interface {
	Send(ctx context.Context, n domain.Notification) error
}

// Clock abstracts time so tests are deterministic.
type Clock interface {
	Now() time.Time
}
