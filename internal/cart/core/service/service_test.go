package service_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/drew/microservice/internal/cart/adapter/repository/memory"
	"github.com/drew/microservice/internal/cart/core/domain"
	"github.com/drew/microservice/internal/cart/core/service"
)

type catalog map[string]domain.Quote

func (c catalog) Quotes(_ context.Context, ids []string) (map[string]domain.Quote, error) {
	out := map[string]domain.Quote{}
	for _, id := range ids {
		if q, ok := c[id]; ok {
			out[id] = q
		}
	}
	return out, nil
}

type fakeOrders struct {
	placed []string // idempotency keys
	err    error
}

func (f *fakeOrders) PlaceOrder(_ context.Context, items []domain.Item, coupon, key string) (domain.OrderRef, error) {
	if f.err != nil {
		return domain.OrderRef{}, f.err
	}
	f.placed = append(f.placed, key)
	return domain.OrderRef{OrderID: "order-for-" + key, Status: "PENDING"}, nil
}

type clock struct{ t time.Time }

func (c *clock) Now() time.Time { return c.t }

var (
	ctx = context.Background()
	t0  = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
)

func newSvc() (*service.Service, *memory.Repository, *fakeOrders, *clock) {
	repo, orders, clk := memory.New(), &fakeOrders{}, &clock{t0}
	cat := catalog{"kb": {Name: "Keyboard", PriceCents: 1000}, "mouse": {Name: "Mouse", PriceCents: 250}}
	return service.New(repo, cat, orders, clk, 24*time.Hour), repo, orders, clk
}

func TestShop(t *testing.T) {
	svc, _, _, _ := newSvc()
	if c, err := svc.Get(ctx, "alice"); err != nil || len(c.Lines) != 0 {
		t.Fatalf("new cart = %+v, %v", c, err)
	}
	_, _ = svc.SetItem(ctx, "alice", "kb", 2)
	c, err := svc.SetItem(ctx, "alice", "mouse", 1)
	if err != nil || c.SubtotalCents != 2250 || len(c.Lines) != 2 {
		t.Fatalf("cart = %+v, %v", c, err)
	}
	if _, err := svc.SetItem(ctx, "alice", "ghost", 1); !errors.Is(err, domain.ErrProductNotFound) {
		t.Fatalf("unknown product err = %v", err)
	}
	c, _ = svc.SetItem(ctx, "alice", "kb", 0)
	if len(c.Lines) != 1 {
		t.Fatalf("remove failed: %+v", c)
	}
	if c, _ = svc.SetCoupon(ctx, "alice", " save10 "); c.CouponCode != "SAVE10" {
		t.Fatalf("coupon = %q", c.CouponCode)
	}
	if other, _ := svc.Get(ctx, "bob"); len(other.Lines) != 0 {
		t.Fatal("carts are per customer")
	}
}

func TestCheckout(t *testing.T) {
	svc, repo, orders, _ := newSvc()
	if _, err := svc.Checkout(ctx, "alice"); !errors.Is(err, domain.ErrEmptyCart) {
		t.Fatalf("empty cart err = %v", err)
	}
	_, _ = svc.SetItem(ctx, "alice", "kb", 1)
	ref, err := svc.Checkout(ctx, "alice")
	if err != nil || ref.OrderID == "" {
		t.Fatalf("checkout = %+v, %v", ref, err)
	}
	if _, err := repo.Find(ctx, "alice"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatal("cart not emptied")
	}
	if len(orders.placed) != 1 {
		t.Fatalf("idempotency keys = %v", orders.placed)
	}
}

// Regression: after a checkout the next cart starts at version 1 again. If
// the key were only the version, the second checkout would get the first
// order back.
func TestCheckout_NewCartNewKey(t *testing.T) {
	svc, _, orders, clk := newSvc()
	_, _ = svc.SetItem(ctx, "alice", "kb", 1)
	_, _ = svc.Checkout(ctx, "alice")
	clk.t = clk.t.Add(time.Minute)
	_, _ = svc.SetItem(ctx, "alice", "mouse", 1)
	_, _ = svc.Checkout(ctx, "alice")
	if len(orders.placed) != 2 || orders.placed[0] == orders.placed[1] {
		t.Fatalf("keys = %v: two different carts must be two orders", orders.placed)
	}
}

func TestCheckout_FailureKeepsTheCart(t *testing.T) {
	svc, repo, orders, _ := newSvc()
	_, _ = svc.SetItem(ctx, "alice", "kb", 1)
	orders.err = domain.ErrCouponExhausted
	if _, err := svc.Checkout(ctx, "alice"); !errors.Is(err, domain.ErrCouponExhausted) {
		t.Fatalf("err = %v", err)
	}
	if c, err := repo.Find(ctx, "alice"); err != nil || len(c.Items) != 1 {
		t.Fatal("a failed checkout lost the cart")
	}
	// Retrying the same cart uses the same key, so order can de-duplicate.
	orders.err = nil
	_, _ = svc.Checkout(ctx, "alice")
	orders.err = errors.New("timeout") // pretend the reply was lost, and retry
	_, _ = repo.Find(ctx, "alice")
	if len(orders.placed) != 1 {
		t.Fatalf("keys = %v", orders.placed)
	}
}

func TestExpireIdle(t *testing.T) {
	svc, repo, _, clk := newSvc()
	_, _ = svc.SetItem(ctx, "alice", "kb", 1)
	clk.t = t0.Add(23 * time.Hour)
	_, _ = svc.SetItem(ctx, "bob", "kb", 1)
	clk.t = t0.Add(25 * time.Hour)
	if n, err := svc.ExpireIdle(ctx); err != nil || n != 1 {
		t.Fatalf("expired %d, %v; want alice's only", n, err)
	}
	if _, err := repo.Find(ctx, "bob"); err != nil {
		t.Fatal("bob's cart expired too soon")
	}
}
