// Package repotest is the contract every shipment repository must meet.
package repotest

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/drew/microservice/internal/pkg/outbox"
	"github.com/drew/microservice/internal/shipping/core/domain"
	"github.com/drew/microservice/internal/shipping/core/port"
)

// Repo is everything shipping needs from storage.
type Repo interface {
	port.ShipmentRepository
	outbox.Store
}

var t0 = time.Date(2026, 3, 14, 15, 9, 26, 535_897_000, time.UTC)

func pending(id string) domain.Shipment {
	s, _ := domain.NewPending(id, "alice", domain.Address{Name: "Alice", Line1: "1 Main St", City: "Berlin", PostalCode: "10115", Country: "DE"}, t0)
	return s
}

func packing(id string, due time.Time) domain.Shipment {
	s := pending(id)
	s.Status, s.NextStepAt = domain.StatusPacking, due
	return s
}

// Run executes the contract against fresh repositories from newRepo.
func Run(t *testing.T, newRepo func(t *testing.T) Repo) {
	ctx := context.Background()

	t.Run("insert, find, update", func(t *testing.T) {
		repo := newRepo(t)
		s := pending("o1")
		if err := repo.Insert(ctx, s); err != nil {
			t.Fatal(err)
		}
		if err := repo.Insert(ctx, s); !errors.Is(err, domain.ErrConflict) {
			t.Fatalf("second insert err = %v", err)
		}
		got, err := repo.FindByOrder(ctx, "o1")
		if err != nil || got.Address.City != "Berlin" || got.Status != domain.StatusAwaitingPayment || !got.NextStepAt.IsZero() {
			t.Fatalf("got %+v, %v", got, err)
		}
		got.Activate(t0, time.Minute)
		if err := repo.Update(ctx, got); err != nil {
			t.Fatal(err)
		}
		if err := repo.Update(ctx, s); !errors.Is(err, domain.ErrConflict) {
			t.Fatalf("stale update err = %v", err)
		}
		again, _ := repo.FindByOrder(ctx, "o1")
		if again.Status != domain.StatusPacking || !again.NextStepAt.Equal(t0.Add(time.Minute)) || again.Version != 1 {
			t.Fatalf("after update %+v", again)
		}
		if _, err := repo.FindByOrder(ctx, "nope"); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("missing err = %v", err)
		}
	})

	t.Run("claim due: only due rows, oldest first, with events", func(t *testing.T) {
		repo := newRepo(t)
		_ = repo.Insert(ctx, packing("later", t0.Add(time.Hour)))
		_ = repo.Insert(ctx, packing("second", t0.Add(-time.Minute)))
		_ = repo.Insert(ctx, packing("first", t0.Add(-time.Hour)))
		_ = repo.Insert(ctx, pending("unpaid"))
		var order []string
		n, err := repo.ClaimDue(ctx, t0, 10, func(s *domain.Shipment) *domain.Event {
			order = append(order, s.OrderID)
			typ, _ := s.Advance(t0, time.Minute, "T-"+s.OrderID)
			ev := domain.NewEvent(typ, *s, t0)
			return &ev
		})
		if err != nil || n != 2 || len(order) != 2 || order[0] != "first" || order[1] != "second" {
			t.Fatalf("claimed %d %v, %v", n, order, err)
		}
		if got, _ := repo.FindByOrder(ctx, "first"); got.Status != domain.StatusShipped || got.TrackingNumber != "T-first" {
			t.Fatalf("first = %+v", got)
		}
		var subjects []string
		_, _ = repo.PublishPending(ctx, 10, func(_ context.Context, m outbox.Message) error {
			subjects = append(subjects, m.Subject)
			return nil
		})
		if len(subjects) != 2 || subjects[0] != "shipments.shipped" {
			t.Fatalf("outbox = %v", subjects)
		}
	})

	// Several couriers at once must never move one parcel twice.
	t.Run("concurrent claims don't overlap", func(t *testing.T) {
		repo := newRepo(t)
		for i := range 30 {
			_ = repo.Insert(ctx, packing(fmt.Sprint("o", i), t0.Add(-time.Minute)))
		}
		var moved atomic.Int32
		seen := sync.Map{}
		var wg sync.WaitGroup
		for range 5 {
			wg.Go(func() {
				_, err := repo.ClaimDue(ctx, t0, 10, func(s *domain.Shipment) *domain.Event {
					if _, dup := seen.LoadOrStore(s.OrderID, true); dup {
						t.Errorf("%s claimed twice", s.OrderID)
					}
					s.NextStepAt = time.Time{} // done for this test
					moved.Add(1)
					return nil
				})
				if err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		// Leftovers (skipped while locked) are picked up by the next round.
		_, _ = repo.ClaimDue(ctx, t0, 100, func(s *domain.Shipment) *domain.Event {
			if _, dup := seen.LoadOrStore(s.OrderID, true); dup {
				t.Errorf("%s claimed twice", s.OrderID)
			}
			s.NextStepAt = time.Time{}
			moved.Add(1)
			return nil
		})
		if moved.Load() != 30 {
			t.Fatalf("moved %d parcels, want 30", moved.Load())
		}
	})
}
