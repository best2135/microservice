// Package repotest is the contract every port.NotificationRepository must
// meet; the memory and Postgres adapters both run it.
package repotest

import (
	"context"
	"testing"
	"time"

	"github.com/drew/microservice/internal/notification/core/domain"
	"github.com/drew/microservice/internal/notification/core/port"
)

var t0 = time.Date(2026, 3, 14, 15, 9, 26, 535_897_000, time.UTC)

func note(id, customer string, at time.Time) domain.Notification {
	return domain.Notification{
		ID: id, Audience: domain.AudienceCustomer, CustomerID: customer, Email: customer + "@example.com",
		OrderID: "o-" + id, Kind: domain.KindOrderConfirmed, Message: "hi " + id, CreatedAt: at,
	}
}

// Run executes the contract against fresh repositories from newRepo.
func Run(t *testing.T, newRepo func(t *testing.T) port.NotificationRepository) {
	t.Run("save, exists, list", func(t *testing.T) {
		ctx := context.Background()
		repo := newRepo(t)
		want := note("e1", "alice", t0)
		if ok, _ := repo.Exists(ctx, "e1"); ok {
			t.Fatal("exists before save")
		}
		if err := repo.Save(ctx, want); err != nil {
			t.Fatal(err)
		}
		if ok, err := repo.Exists(ctx, "e1"); !ok || err != nil {
			t.Fatalf("Exists = %v, %v", ok, err)
		}
		got, err := repo.ListByCustomer(ctx, "alice", 10)
		if err != nil || len(got) != 1 {
			t.Fatalf("List = %+v, %v", got, err)
		}
		if g := got[0]; g.ID != want.ID || g.OrderID != want.OrderID || g.Kind != want.Kind || g.Message != want.Message ||
			g.Email != want.Email || g.Audience != want.Audience || !g.CreatedAt.Equal(want.CreatedAt) {
			t.Fatalf("got %+v, want %+v", g, want)
		}
	})

	t.Run("saving an existing id changes nothing", func(t *testing.T) {
		ctx := context.Background()
		repo := newRepo(t)
		_ = repo.Save(ctx, note("e1", "alice", t0))
		changed := note("e1", "alice", t0.Add(time.Hour))
		changed.Message = "changed"
		if err := repo.Save(ctx, changed); err != nil {
			t.Fatal(err)
		}
		got, _ := repo.ListByCustomer(ctx, "alice", 10)
		if len(got) != 1 || got[0].Message != "hi e1" {
			t.Fatalf("got %+v", got)
		}
	})

	t.Run("admin alerts are separate", func(t *testing.T) {
		ctx := context.Background()
		repo := newRepo(t)
		_ = repo.Save(ctx, note("c1", "alice", t0))
		alert := domain.Notification{ID: "a1", Audience: domain.AudienceAdmins, Kind: domain.KindLowStock, Message: "low", CreatedAt: t0}
		_ = repo.Save(ctx, alert)
		admins, _ := repo.ListByAudience(ctx, domain.AudienceAdmins, 10)
		if len(admins) != 1 || admins[0].ID != "a1" {
			t.Fatalf("admin alerts = %+v", admins)
		}
		if mine, _ := repo.ListByCustomer(ctx, "", 10); len(mine) != 0 {
			t.Fatalf("admin alert leaked into a customer list: %+v", mine)
		}
	})

	t.Run("list is per customer, newest first, limited", func(t *testing.T) {
		ctx := context.Background()
		repo := newRepo(t)
		_ = repo.Save(ctx, note("old", "alice", t0))
		_ = repo.Save(ctx, note("new", "alice", t0.Add(2*time.Minute)))
		_ = repo.Save(ctx, note("mid", "alice", t0.Add(time.Minute)))
		_ = repo.Save(ctx, note("bob1", "bob", t0.Add(time.Hour)))

		got, _ := repo.ListByCustomer(ctx, "alice", 2)
		if len(got) != 2 || got[0].ID != "new" || got[1].ID != "mid" {
			t.Fatalf("got %+v, want [new mid]", got)
		}
		if none, err := repo.ListByCustomer(ctx, "nobody", 10); err != nil || none == nil || len(none) != 0 {
			t.Fatalf("empty list = %#v, %v; want empty non-nil slice", none, err)
		}
	})
}
