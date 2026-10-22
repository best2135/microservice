// Package port declares the boundaries of the customer hexagon.
//
//	            driving side                        driven side
//	HTTP handler ──▶ CustomerService ──▶ [ core ] ──▶ CustomerRepository ◀── memory / postgres
//	gRPC server  ──▶                               ──▶ Clock
package port

import (
	"context"
	"time"

	"github.com/drew/microservice/internal/customer/core/domain"
)

// CustomerService is the driving port.
type CustomerService interface {
	// Get returns a profile to its owner or an admin.
	Get(ctx context.Context, actor domain.Actor, id string) (domain.Customer, error)
	// Lookup returns any profile without an actor. Only the internal gRPC
	// adapter calls it; other services are trusted callers.
	Lookup(ctx context.Context, id string) (domain.Customer, error)
	// UpdateProfile creates or replaces the actor's own profile.
	UpdateProfile(ctx context.Context, actor domain.Actor, p domain.Profile) (domain.Customer, error)
}

// CustomerRepository stores profiles.
type CustomerRepository interface {
	// FindByID returns domain.ErrNotFound if there is no profile.
	FindByID(ctx context.Context, id string) (domain.Customer, error)
	// Save inserts or replaces c. CreatedAt of an existing profile is kept.
	Save(ctx context.Context, c domain.Customer) error
}

// Clock abstracts time so tests are deterministic.
type Clock interface {
	Now() time.Time
}
