// Package repotest is the contract every order repository must meet. Each
// adapter's tests call Run, so the in-memory and Postgres repositories are
// held to exactly the same behaviour and can be swapped safely.
package repotest

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/drew/microservice/internal/order/core/domain"
	"github.com/drew/microservice/internal/order/core/port"
	"github.com/drew/microservice/internal/pkg/events"
	"github.com/drew/microservice/internal/pkg/outbox"
	eventsv1 "github.com/drew/microservice/pkg/pb/events/v1"
)

// Repo is everything the order service needs from storage.
type Repo interface {
	port.OrderRepository
	port.CouponRepository
	outbox.Store
}

var created = time.Date(2026, 3, 14, 15, 9, 26, 535_897_000, time.UTC)

// Run executes the contract against fresh repositories from newRepo.
func Run(t *testing.T, newRepo func(t *testing.T) Repo) {
	ctx := context.Background()

	t.Run("create and find", func(t *testing.T) {
		repo := newRepo(t)
		want := sampleOrder("o1")
		if err := repo.Create(ctx, want); err != nil {
			t.Fatalf("Create: %v", err)
		}
		got, err := repo.FindByID(ctx, "o1")
		if err != nil {
			t.Fatalf("FindByID: %v", err)
		}
		assertEqual(t, got, want)
	})

	t.Run("a duplicate id changes nothing", func(t *testing.T) {
		repo := newRepo(t)
		_ = repo.CreateCoupon(ctx, coupon("ONCE", 2))
		o := withCoupon(sampleOrder("o1"), "ONCE")
		_ = repo.Create(ctx, o, domain.NewEvent(domain.EventOrderPlaced, o, created))
		if err := repo.Create(ctx, o, domain.NewEvent(domain.EventOrderPlaced, o, created)); !errors.Is(err, domain.ErrOrderExists) {
			t.Fatalf("err = %v, want ErrOrderExists", err)
		}
		if c, _ := repo.FindCoupon(ctx, "ONCE"); c.Redemptions != 1 {
			t.Fatalf("redemptions = %d: the failed create took a coupon use", c.Redemptions)
		}
	})

	t.Run("update changes status and bumps the version", func(t *testing.T) {
		repo := newRepo(t)
		o := sampleOrder("o1")
		_ = repo.Create(ctx, o)
		o.Status, o.FailureReason, o.UpdatedAt = domain.StatusFailed, domain.ReasonOutOfStock, created.Add(time.Minute)
		if err := repo.Update(ctx, o, false); err != nil {
			t.Fatalf("Update: %v", err)
		}
		got, _ := repo.FindByID(ctx, "o1")
		o.Version = 1
		assertEqual(t, got, o)
	})

	t.Run("update from a stale version conflicts", func(t *testing.T) {
		repo := newRepo(t)
		o := sampleOrder("o1")
		_ = repo.Create(ctx, o)
		first, second := o, o // two workers loaded version 0
		first.Status, second.Status = domain.StatusAwaitingPayment, domain.StatusFailed
		if err := repo.Update(ctx, first, false); err != nil {
			t.Fatal(err)
		}
		if err := repo.Update(ctx, second, false); !errors.Is(err, domain.ErrConflict) {
			t.Fatalf("stale update err = %v, want ErrConflict", err)
		}
		if got, _ := repo.FindByID(ctx, "o1"); got.Status != domain.StatusAwaitingPayment {
			t.Fatalf("stale write won: %s", got.Status)
		}
	})

	t.Run("concurrent updates: exactly one wins", func(t *testing.T) {
		repo := newRepo(t)
		o := sampleOrder("o1")
		_ = repo.Create(ctx, o)
		var won, conflicts atomic.Int32
		var wg sync.WaitGroup
		for range 10 {
			wg.Go(func() {
				err := repo.Update(ctx, o, false)
				switch {
				case err == nil:
					won.Add(1)
				case errors.Is(err, domain.ErrConflict):
					conflicts.Add(1)
				default:
					t.Errorf("unexpected: %v", err)
				}
			})
		}
		wg.Wait()
		if won.Load() != 1 || conflicts.Load() != 9 {
			t.Fatalf("won %d, conflicts %d; want 1 and 9", won.Load(), conflicts.Load())
		}
	})

	t.Run("update of a missing order", func(t *testing.T) {
		if err := newRepo(t).Update(ctx, sampleOrder("nope"), false); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("err = %v, want ErrNotFound", err)
		}
	})

	t.Run("stored copy is isolated", func(t *testing.T) {
		repo := newRepo(t)
		o := sampleOrder("o1")
		_ = repo.Create(ctx, o)
		o.Items[0].Quantity = 99
		got, _ := repo.FindByID(ctx, "o1")
		if got.Items[0].Quantity != 1 {
			t.Fatal("stored order changed through the caller's slice")
		}
		got.Items[0].Quantity = 42
		if again, _ := repo.FindByID(ctx, "o1"); again.Items[0].Quantity != 1 {
			t.Fatal("stored order changed through a returned slice")
		}
	})

	t.Run("list by customer: own orders, newest first, limited", func(t *testing.T) {
		repo := newRepo(t)
		for i, id := range []string{"o1", "o2", "o3", "o4"} {
			o := sampleOrder(id)
			o.CreatedAt = created.Add(time.Duration(i) * time.Minute)
			if id == "o4" {
				o.CreatedAt = created.Add(2 * time.Minute) // ties with o3: ID breaks it
			}
			if err := repo.Create(ctx, o); err != nil {
				t.Fatal(err)
			}
		}
		bob := sampleOrder("o5")
		bob.CustomerID = "bob"
		if err := repo.Create(ctx, bob); err != nil {
			t.Fatal(err)
		}

		got, err := repo.ListByCustomer(ctx, "alice", 3)
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, o := range got {
			ids = append(ids, o.ID)
		}
		if fmt.Sprint(ids) != "[o4 o3 o2]" {
			t.Fatalf("ids = %v, want [o4 o3 o2]", ids)
		}
		want := sampleOrder("o2")
		want.CreatedAt = created.Add(time.Minute)
		assertEqual(t, got[2], want) // whole order, items included

		if got, err := repo.ListByCustomer(ctx, "nobody", 10); err != nil || len(got) != 0 {
			t.Fatalf("nobody: %v, %v", got, err)
		}
	})

	t.Run("not found", func(t *testing.T) {
		if _, err := newRepo(t).FindByID(ctx, "missing"); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("err = %v, want ErrNotFound", err)
		}
	})

	t.Run("cancelled context", func(t *testing.T) {
		cctx, cancel := context.WithCancel(ctx)
		cancel()
		repo := newRepo(t)
		o := sampleOrder("o1")
		if err := repo.Create(cctx, o, domain.NewEvent(domain.EventOrderPlaced, o, created)); !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if got := drain(t, repo); len(got) != 0 {
			t.Fatalf("failed Create left %d events in the outbox", len(got))
		}
	})

	// ---- outbox ----

	t.Run("events are stored with the order", func(t *testing.T) {
		repo := newRepo(t)
		o := sampleOrder("o1")
		if err := repo.Create(ctx, o, domain.NewEvent(domain.EventOrderPlaced, o, created)); err != nil {
			t.Fatal(err)
		}
		got := drain(t, repo)
		if len(got) != 1 || got[0].ID != "order.placed:o1" || got[0].Subject != events.OrderPlaced {
			t.Fatalf("outbox = %+v", got)
		}
		var ev eventsv1.OrderPlaced
		if err := proto.Unmarshal(got[0].Payload, &ev); err != nil {
			t.Fatal(err)
		}
		if ev.GetOrderId() != "o1" || ev.GetTotalCents() != o.TotalCents() || len(ev.GetLines()) != 2 ||
			ev.GetShippingAddress().GetCity() != "Oxford" || ev.GetCouponCode() != "" {
			t.Fatalf("payload = %v", &ev)
		}
		if again := drain(t, repo); len(again) != 0 {
			t.Fatalf("published message offered again: %+v", again)
		}
	})

	t.Run("update stores events too, in order", func(t *testing.T) {
		repo := newRepo(t)
		o := sampleOrder("o1")
		_ = repo.Create(ctx, o, domain.NewEvent(domain.EventOrderPlaced, o, created))
		_, _ = o.Cancel(created.Add(time.Second))
		ev := domain.NewEvent(domain.EventOrderCancelled, o, o.UpdatedAt)
		ev.PreviousStatus = domain.StatusPending
		if err := repo.Update(ctx, o, false, ev); err != nil {
			t.Fatal(err)
		}
		got := drain(t, repo)
		if len(got) != 2 || got[0].Subject != events.OrderPlaced || got[1].Subject != events.OrderCancelled {
			t.Fatalf("outbox order = %+v", got)
		}
		var cancelled eventsv1.OrderCancelled
		_ = proto.Unmarshal(got[1].Payload, &cancelled)
		if cancelled.GetPreviousStatus() != "PENDING" || len(cancelled.GetLines()) != 2 {
			t.Fatalf("cancelled payload = %v", &cancelled)
		}
	})

	t.Run("a repeated event is ignored", func(t *testing.T) {
		repo := newRepo(t)
		o := sampleOrder("o1")
		ev := domain.NewEvent(domain.EventOrderPlaced, o, created)
		_ = repo.Create(ctx, o, ev)
		_ = repo.Update(ctx, o, false, ev) // pending duplicate
		if got := drain(t, repo); len(got) != 1 {
			t.Fatalf("outbox holds %d copies, want 1", len(got))
		}
		o.Version = 1
		_ = repo.Update(ctx, o, false, ev) // duplicate of an already published event
		if got := drain(t, repo); len(got) != 0 {
			t.Fatalf("already-published event queued again")
		}
	})

	t.Run("publish failure keeps the rest", func(t *testing.T) {
		repo := newRepo(t)
		for _, id := range []string{"a", "b", "c"} {
			o := sampleOrder(id)
			_ = repo.Create(ctx, o, domain.NewEvent(domain.EventOrderPlaced, o, created))
		}
		calls := 0
		n, err := repo.PublishPending(ctx, 10, func(context.Context, outbox.Message) error {
			if calls++; calls == 2 {
				return errors.New("broker down")
			}
			return nil
		})
		if n != 1 || err == nil {
			t.Fatalf("PublishPending = %d, %v; want 1 and the error", n, err)
		}
		if got := drain(t, repo); len(got) != 2 || got[0].ID != "order.placed:b" {
			t.Fatalf("remaining = %+v, want b and c", got)
		}
	})

	// ---- coupons ----

	t.Run("coupons: create, find, list, duplicate", func(t *testing.T) {
		repo := newRepo(t)
		want := coupon("SAVE10", 5)
		if err := repo.CreateCoupon(ctx, want); err != nil {
			t.Fatal(err)
		}
		if err := repo.CreateCoupon(ctx, want); !errors.Is(err, domain.ErrCouponExists) {
			t.Fatalf("duplicate err = %v, want ErrCouponExists", err)
		}
		got, err := repo.FindCoupon(ctx, "SAVE10")
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("FindCoupon = %+v, %v; want %+v", got, err, want)
		}
		if _, err := repo.FindCoupon(ctx, "NOPE"); !errors.Is(err, domain.ErrCouponInvalid) {
			t.Fatalf("unknown err = %v, want ErrCouponInvalid", err)
		}
		_ = repo.CreateCoupon(ctx, coupon("A-FIRST", 1))
		list, _ := repo.ListCoupons(ctx)
		if len(list) != 2 || list[0].Code != "A-FIRST" {
			t.Fatalf("list = %+v", list)
		}
	})

	t.Run("coupons: creating an order redeems, failing it gives back", func(t *testing.T) {
		repo := newRepo(t)
		_ = repo.CreateCoupon(ctx, coupon("ONCE", 1))
		o := withCoupon(sampleOrder("o1"), "ONCE")
		if err := repo.Create(ctx, o); err != nil {
			t.Fatal(err)
		}
		if c, _ := repo.FindCoupon(ctx, "ONCE"); c.Redemptions != 1 {
			t.Fatalf("redemptions = %d, want 1", c.Redemptions)
		}
		if err := repo.Create(ctx, withCoupon(sampleOrder("o2"), "ONCE")); !errors.Is(err, domain.ErrCouponExhausted) {
			t.Fatalf("second use err = %v, want ErrCouponExhausted", err)
		}
		if _, err := repo.FindByID(ctx, "o2"); !errors.Is(err, domain.ErrNotFound) {
			t.Fatal("order saved although its coupon was refused")
		}
		o.Status = domain.StatusFailed
		if err := repo.Update(ctx, o, true); err != nil {
			t.Fatal(err)
		}
		if c, _ := repo.FindCoupon(ctx, "ONCE"); c.Redemptions != 0 {
			t.Fatalf("redemptions after release = %d, want 0", c.Redemptions)
		}
		if err := repo.Create(ctx, withCoupon(sampleOrder("o3"), "ONCE")); err != nil {
			t.Fatalf("reuse after release: %v", err)
		}
	})

	t.Run("coupons: an unknown code rejects the order", func(t *testing.T) {
		if err := newRepo(t).Create(ctx, withCoupon(sampleOrder("o1"), "GHOST")); !errors.Is(err, domain.ErrCouponInvalid) {
			t.Fatalf("err = %v, want ErrCouponInvalid", err)
		}
	})

	// 20 customers race for a single-use code: exactly one gets it.
	t.Run("coupons: the limit holds under concurrency", func(t *testing.T) {
		repo := newRepo(t)
		_ = repo.CreateCoupon(ctx, coupon("RACE", 1))
		var ok, exhausted atomic.Int32
		var wg sync.WaitGroup
		for i := range 20 {
			wg.Go(func() {
				err := repo.Create(ctx, withCoupon(sampleOrder(fmt.Sprint("o", i)), "RACE"))
				switch {
				case err == nil:
					ok.Add(1)
				case errors.Is(err, domain.ErrCouponExhausted):
					exhausted.Add(1)
				default:
					t.Errorf("unexpected: %v", err)
				}
			})
		}
		wg.Wait()
		if ok.Load() != 1 || exhausted.Load() != 19 {
			t.Fatalf("succeeded %d, exhausted %d; want 1 and 19", ok.Load(), exhausted.Load())
		}
	})
}

func sampleOrder(id string) domain.Order {
	return domain.Order{
		ID:         id,
		CustomerID: "alice",
		Status:     domain.StatusPending,
		CreatedAt:  created,
		UpdatedAt:  created,
		ShippingAddress: domain.Address{
			Name: "Alice Liddell", Line1: "1 Rabbit Hole", Line2: "Flat 2", City: "Oxford", PostalCode: "OX1 1AA", Country: "GB",
		},
		Items: []domain.Item{
			{ProductID: "kb", Name: "Keyboard", Quantity: 1, UnitPriceCents: 12999},
			{ProductID: "mouse", Name: "Mouse", Quantity: 2, UnitPriceCents: 4999},
		},
	}
}

func withCoupon(o domain.Order, code string) domain.Order {
	o.Discount = domain.Discount{CouponCode: code, Cents: 500}
	return o
}

func coupon(code string, max int) domain.Coupon {
	return domain.Coupon{
		Code: code, PercentOff: 10, MinSubtotalCents: 100, ExpiresAt: created.Add(24 * time.Hour),
		MaxRedemptions: max, CreatedAt: created,
	}
}

// drain publishes everything pending into a slice.
func drain(t *testing.T, s outbox.Store) []outbox.Message {
	t.Helper()
	var got []outbox.Message
	if _, err := s.PublishPending(context.Background(), 100, func(_ context.Context, m outbox.Message) error {
		got = append(got, m)
		return nil
	}); err != nil {
		t.Fatalf("PublishPending: %v", err)
	}
	return got
}

func assertEqual(t *testing.T, got, want domain.Order) {
	t.Helper()
	if !got.CreatedAt.Equal(want.CreatedAt) || !got.UpdatedAt.Equal(want.UpdatedAt) {
		t.Errorf("timestamps = %v/%v, want %v/%v", got.CreatedAt, got.UpdatedAt, want.CreatedAt, want.UpdatedAt)
	}
	got.CreatedAt, got.UpdatedAt = want.CreatedAt, want.UpdatedAt
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
}
