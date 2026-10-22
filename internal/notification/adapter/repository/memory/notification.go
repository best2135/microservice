// Package memory is an in-memory NotificationRepository.
package memory

import (
	"cmp"
	"context"
	"slices"
	"sync"

	"github.com/drew/microservice/internal/notification/core/domain"
	"github.com/drew/microservice/internal/notification/core/port"
)

// Repository keeps notifications in a map.
type Repository struct {
	mu    sync.RWMutex
	items map[string]domain.Notification
}

var _ port.NotificationRepository = (*Repository)(nil)

// New returns an empty repository.
func New() *Repository { return &Repository{items: make(map[string]domain.Notification)} }

func (r *Repository) Exists(ctx context.Context, id string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	_, ok := r.items[id]
	return ok, nil
}

func (r *Repository) Save(ctx context.Context, n domain.Notification) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.items[n.ID]; !ok {
		r.items[n.ID] = n
	}
	return nil
}

func (r *Repository) ListByCustomer(_ context.Context, customerID string, limit int) ([]domain.Notification, error) {
	return r.list(limit, func(n domain.Notification) bool {
		return n.Audience == domain.AudienceCustomer && n.CustomerID == customerID
	}), nil
}

func (r *Repository) ListByAudience(_ context.Context, audience domain.Audience, limit int) ([]domain.Notification, error) {
	return r.list(limit, func(n domain.Notification) bool { return n.Audience == audience }), nil
}

func (r *Repository) list(limit int, match func(domain.Notification) bool) []domain.Notification {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := []domain.Notification{}
	for _, n := range r.items {
		if match(n) {
			out = append(out, n)
		}
	}
	slices.SortFunc(out, func(a, b domain.Notification) int {
		return cmp.Or(b.CreatedAt.Compare(a.CreatedAt), cmp.Compare(b.ID, a.ID))
	})
	return out[:min(limit, len(out))]
}
