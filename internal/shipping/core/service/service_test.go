package service_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/drew/microservice/internal/pkg/outbox"
	"github.com/drew/microservice/internal/shipping/adapter/repository/memory"
	"github.com/drew/microservice/internal/shipping/core/domain"
	"github.com/drew/microservice/internal/shipping/core/service"
)

type clock struct{ t time.Time }

func (c *clock) Now() time.Time { return c.t }

type seqTracking struct{ n int }

func (s *seqTracking) NewTrackingNumber() string { s.n++; return "T" + string(rune('0'+s.n)) }

const step = 10 * time.Second

var (
	ctx  = context.Background()
	addr = domain.Address{Name: "Alice", Line1: "1 Main St", City: "Berlin", PostalCode: "10115", Country: "DE"}
)

func newSvc() (*service.Service, *memory.Repository, *clock) {
	repo, clk := memory.New(), &clock{time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	return service.New(repo, &seqTracking{}, clk, step), repo, clk
}

func subjects(t *testing.T, repo *memory.Repository) []string {
	var out []string
	_, _ = repo.PublishPending(ctx, 100, func(_ context.Context, m outbox.Message) error {
		out = append(out, m.Subject)
		return nil
	})
	return out
}

func TestDelivery(t *testing.T) {
	svc, repo, clk := newSvc()
	_, _ = svc.RecordPending(ctx, "o1", "alice", addr)
	if s, err := svc.Activate(ctx, "o1"); err != nil || s.Status != domain.StatusPacking {
		t.Fatalf("activate = %+v, %v", s, err)
	}
	if n, _ := svc.AdvanceDue(ctx); n != 0 {
		t.Fatal("moved before it was due")
	}
	clk.t = clk.t.Add(step)
	if n, _ := svc.AdvanceDue(ctx); n != 1 {
		t.Fatal("not shipped when due")
	}
	clk.t = clk.t.Add(step)
	_, _ = svc.AdvanceDue(ctx)
	s, _ := repo.FindByOrder(ctx, "o1")
	if s.Status != domain.StatusDelivered || s.TrackingNumber != "T1" {
		t.Fatalf("final = %+v", s)
	}
	if got := subjects(t, repo); !slices.Equal(got, []string{"shipments.shipped", "shipments.delivered"}) {
		t.Fatalf("outbox = %v", got)
	}
}

func TestActivateBeforePlaced(t *testing.T) {
	svc, _, _ := newSvc()
	if _, err := svc.Activate(ctx, "o1"); !errors.Is(err, domain.ErrUnknownOrder) {
		t.Fatalf("err = %v, want ErrUnknownOrder (retry until orders.placed arrives)", err)
	}
}

func TestCancel(t *testing.T) {
	t.Run("before it ships", func(t *testing.T) {
		svc, repo, clk := newSvc()
		_, _ = svc.RecordPending(ctx, "o1", "alice", addr)
		_, _ = svc.Activate(ctx, "o1")
		if s, _ := svc.Cancel(ctx, "o1"); s.Status != domain.StatusCancelled {
			t.Fatalf("status = %s", s.Status)
		}
		clk.t = clk.t.Add(time.Hour)
		if n, _ := svc.AdvanceDue(ctx); n != 0 {
			t.Fatal("courier moved a cancelled parcel")
		}
		if got := subjects(t, repo); len(got) != 0 {
			t.Fatalf("outbox = %v", got)
		}
	})

	t.Run("too late once shipped", func(t *testing.T) {
		svc, _, clk := newSvc()
		_, _ = svc.RecordPending(ctx, "o1", "alice", addr)
		_, _ = svc.Activate(ctx, "o1")
		clk.t = clk.t.Add(step)
		_, _ = svc.AdvanceDue(ctx)
		if s, _ := svc.Cancel(ctx, "o1"); s.Status != domain.StatusShipped {
			t.Fatalf("status = %s, want SHIPPED (parcel already left)", s.Status)
		}
	})

	t.Run("before orders.placed: tombstone", func(t *testing.T) {
		svc, _, _ := newSvc()
		_, _ = svc.Cancel(ctx, "o1")
		if s, _ := svc.RecordPending(ctx, "o1", "alice", addr); s.Status != domain.StatusCancelled {
			t.Fatalf("late placed resurrected the shipment: %+v", s)
		}
		if s, _ := svc.Activate(ctx, "o1"); s.Status != domain.StatusCancelled {
			t.Fatalf("activated a cancelled shipment: %+v", s)
		}
	})
}

func TestGet_Visibility(t *testing.T) {
	svc, _, _ := newSvc()
	_, _ = svc.RecordPending(ctx, "o1", "alice", addr)
	if _, err := svc.Get(ctx, domain.Actor{ID: "bob"}, "o1"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("stranger err = %v", err)
	}
	if _, err := svc.Get(ctx, domain.Actor{ID: "alice"}, "o1"); err != nil {
		t.Fatal(err)
	}
}
