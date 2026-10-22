// Package repotest is the contract every payment repository must meet.
package repotest

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/drew/microservice/internal/payment/core/domain"
	"github.com/drew/microservice/internal/payment/core/port"
	"github.com/drew/microservice/internal/pkg/outbox"
)

// Repo is everything payment needs from storage.
type Repo interface {
	port.PaymentRepository
	outbox.Store
}

var t0 = time.Date(2026, 3, 14, 15, 9, 26, 535_897_000, time.UTC)

func intent(id string) domain.Payment {
	p, _ := domain.NewIntent(id, "alice", 12999, t0)
	return p
}

// Run executes the contract against fresh repositories from newRepo.
func Run(t *testing.T, newRepo func(t *testing.T) Repo) {
	ctx := context.Background()

	t.Run("insert and find", func(t *testing.T) {
		repo := newRepo(t)
		if err := repo.Insert(ctx, intent("o1")); err != nil {
			t.Fatal(err)
		}
		got, err := repo.FindByOrder(ctx, "o1")
		if err != nil || got.CustomerID != "alice" || got.AmountCents != 12999 || got.Status != domain.StatusAwaitingStock || !got.CreatedAt.Equal(t0) {
			t.Fatalf("got %+v, %v", got, err)
		}
		if err := repo.Insert(ctx, intent("o1")); !errors.Is(err, domain.ErrConflict) {
			t.Fatalf("second insert err = %v, want ErrConflict", err)
		}
		if _, err := repo.FindByOrder(ctx, "nope"); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("missing err = %v", err)
		}
	})

	t.Run("update with optimistic locking", func(t *testing.T) {
		repo := newRepo(t)
		p := intent("o1")
		_ = repo.Insert(ctx, p)
		charged := p
		charged.Status, charged.ProviderRef = domain.StatusCharged, "ch_1"
		if err := repo.Update(ctx, charged, domain.NewEvent(domain.EventSucceeded, charged, t0)); err != nil {
			t.Fatal(err)
		}
		cancelled := p // a second writer that loaded version 0
		cancelled.Status = domain.StatusCancelled
		if err := repo.Update(ctx, cancelled); !errors.Is(err, domain.ErrConflict) {
			t.Fatalf("stale update err = %v, want ErrConflict", err)
		}
		got, _ := repo.FindByOrder(ctx, "o1")
		if got.Status != domain.StatusCharged || got.ProviderRef != "ch_1" || got.Version != 1 {
			t.Fatalf("got %+v", got)
		}
		if err := repo.Update(ctx, intent("ghost")); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("missing update err = %v", err)
		}
	})

	t.Run("events are stored with the change", func(t *testing.T) {
		repo := newRepo(t)
		p := intent("o1")
		_ = repo.Insert(ctx, p)
		p.Status = domain.StatusDeclined
		_ = repo.Update(ctx, p, domain.NewEvent(domain.EventFailed, p, t0))
		var subjects []string
		_, _ = repo.PublishPending(ctx, 10, func(_ context.Context, m outbox.Message) error {
			subjects = append(subjects, m.Subject)
			return nil
		})
		if len(subjects) != 1 || subjects[0] != "payments.failed" {
			t.Fatalf("outbox = %v", subjects)
		}
	})

	t.Run("concurrent inserts: one wins", func(t *testing.T) {
		repo := newRepo(t)
		var won atomic.Int32
		var wg sync.WaitGroup
		for range 10 {
			wg.Go(func() {
				if err := repo.Insert(ctx, intent("o1")); err == nil {
					won.Add(1)
				} else if !errors.Is(err, domain.ErrConflict) {
					t.Errorf("unexpected: %v", err)
				}
			})
		}
		wg.Wait()
		if won.Load() != 1 {
			t.Fatalf("%d inserts won, want 1", won.Load())
		}
	})
}
