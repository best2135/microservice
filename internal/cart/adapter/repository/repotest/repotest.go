// Package repotest is the contract every cart repository must meet.
package repotest

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/drew/microservice/internal/cart/core/domain"
	"github.com/drew/microservice/internal/cart/core/port"
	"github.com/drew/microservice/internal/pkg/outbox"
)

// Repo is everything the cart service needs from storage.
type Repo interface {
	port.CartRepository
	outbox.Store
}

var t0 = time.Date(2026, 3, 14, 15, 9, 26, 535_897_000, time.UTC)

func cart(customer string, updated time.Time, items ...domain.Item) domain.Cart {
	return domain.Cart{CustomerID: customer, Items: items, CouponCode: "SAVE10", CreatedAt: t0, UpdatedAt: updated}
}

// Run executes the contract against fresh repositories from newRepo.
func Run(t *testing.T, newRepo func(t *testing.T) Repo) {
	ctx := context.Background()

	t.Run("save, find, replace", func(t *testing.T) {
		repo := newRepo(t)
		c := cart("alice", t0, domain.Item{ProductID: "kb", Quantity: 2}, domain.Item{ProductID: "mouse", Quantity: 1})
		if err := repo.Save(ctx, c); err != nil {
			t.Fatal(err)
		}
		got, err := repo.Find(ctx, "alice")
		c.Version = 1
		if err != nil || !reflect.DeepEqual(got, c) {
			t.Fatalf("got %+v, %v; want %+v", got, err, c)
		}
		got.Items = got.Items[:1]
		if err := repo.Save(ctx, got); err != nil {
			t.Fatal(err)
		}
		if again, _ := repo.Find(ctx, "alice"); len(again.Items) != 1 || again.Version != 2 {
			t.Fatalf("after replace %+v", again)
		}
		if _, err := repo.Find(ctx, "bob"); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("missing err = %v", err)
		}
	})

	t.Run("stale saves and deletes conflict", func(t *testing.T) {
		repo := newRepo(t)
		_ = repo.Save(ctx, cart("alice", t0))
		if err := repo.Save(ctx, cart("alice", t0)); !errors.Is(err, domain.ErrConflict) {
			t.Fatalf("second insert err = %v", err)
		}
		stale, _ := repo.Find(ctx, "alice")
		fresh := stale
		_ = repo.Save(ctx, fresh) // another tab saves first
		if err := repo.Save(ctx, stale); !errors.Is(err, domain.ErrConflict) {
			t.Fatalf("stale save err = %v", err)
		}
		if err := repo.Delete(ctx, "alice", stale.Version); !errors.Is(err, domain.ErrConflict) {
			t.Fatalf("stale delete err = %v", err)
		}
		if err := repo.Delete(ctx, "alice", stale.Version+1); err != nil {
			t.Fatal(err)
		}
		if err := repo.Delete(ctx, "alice", 1); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("delete missing err = %v", err)
		}
	})

	t.Run("expire idle carts", func(t *testing.T) {
		repo := newRepo(t)
		_ = repo.Save(ctx, cart("old", t0.Add(-48*time.Hour), domain.Item{ProductID: "kb", Quantity: 1}, domain.Item{ProductID: "mouse", Quantity: 3}))
		_ = repo.Save(ctx, cart("fresh", t0))
		var seen []domain.Cart
		n, err := repo.ExpireIdle(ctx, t0.Add(-24*time.Hour), 10, func(c domain.Cart) domain.Event {
			seen = append(seen, c)
			return domain.ExpiredEvent(c, t0)
		})
		if err != nil || n != 1 || len(seen) != 1 || seen[0].CustomerID != "old" || len(seen[0].Items) != 2 {
			t.Fatalf("expired %d %+v, %v", n, seen, err)
		}
		if _, err := repo.Find(ctx, "old"); !errors.Is(err, domain.ErrNotFound) {
			t.Fatal("expired cart still there")
		}
		if _, err := repo.Find(ctx, "fresh"); err != nil {
			t.Fatal("fresh cart expired")
		}
		var subjects []string
		_, _ = repo.PublishPending(ctx, 10, func(_ context.Context, m outbox.Message) error {
			subjects = append(subjects, m.Subject)
			return nil
		})
		if len(subjects) != 1 || subjects[0] != "carts.expired" {
			t.Fatalf("outbox = %v", subjects)
		}
	})
}
