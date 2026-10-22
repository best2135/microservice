package service_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/drew/microservice/internal/gateway/core/domain"
	"github.com/drew/microservice/internal/gateway/core/live"
	"github.com/drew/microservice/internal/gateway/core/port"
	"github.com/drew/microservice/internal/gateway/core/service"
)

// fakeShop serves one mutable order, payment and shipment. Only the reads
// the watcher uses are implemented.
type fakeShop struct {
	port.Shop
	mu       sync.Mutex
	order    domain.Order
	orderErr error
	payment  *domain.Payment
	shipment *domain.Shipment
	reads    int
}

func (f *fakeShop) Order(_ context.Context, id string) (domain.Order, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	if f.orderErr != nil {
		return domain.Order{}, f.orderErr
	}
	return f.order, nil
}

func (f *fakeShop) Payment(context.Context, string) (domain.Payment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.payment == nil {
		return domain.Payment{}, domain.ErrNotFound
	}
	return *f.payment, nil
}

func (f *fakeShop) Shipment(context.Context, string) (domain.Shipment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.shipment == nil {
		return domain.Shipment{}, domain.ErrNotFound
	}
	return *f.shipment, nil
}

func (f *fakeShop) set(fn func(*fakeShop)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

func (f *fakeShop) readCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reads
}

var t0 = time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)

func newShop() *fakeShop {
	return &fakeShop{order: domain.Order{ID: "o1", Status: domain.OrderPending, UpdatedAt: t0}}
}

// fast settles and resyncs quickly; slow effectively never resyncs, so a
// test sees exactly what events cause.
var (
	fast = service.WatchConfig{Settle: 20 * time.Millisecond, Resync: 30 * time.Millisecond, MaxDuration: time.Minute}
	slow = service.WatchConfig{Settle: 20 * time.Millisecond, Resync: time.Hour, MaxDuration: time.Minute}
)

func next(t *testing.T, ch <-chan domain.Order) domain.Order {
	t.Helper()
	select {
	case o, ok := <-ch:
		if !ok {
			t.Fatal("watch ended")
		}
		return o
	case <-time.After(2 * time.Second):
		t.Fatal("no update")
	}
	return domain.Order{}
}

func nothing(t *testing.T, ch <-chan domain.Order, within time.Duration) {
	t.Helper()
	select {
	case o, ok := <-ch:
		if ok {
			t.Fatalf("unexpected update %+v", o)
		}
		t.Fatal("watch ended unexpectedly")
	case <-time.After(within):
	}
}

func ended(t *testing.T, ch <-chan domain.Order) {
	t.Helper()
	select {
	case _, ok := <-ch:
		if ok {
			t.Fatal("got an update, want the watch to end")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("watch did not end")
	}
}

func advance(f *fakeShop, s domain.OrderStatus) {
	f.set(func(f *fakeShop) {
		f.order.Status = s
		f.order.UpdatedAt = f.order.UpdatedAt.Add(time.Second)
	})
}

func TestWatch_FirstValueThenChangesOnEvents(t *testing.T) {
	shop, hub := newShop(), live.NewHub()
	ch, err := service.NewWatcher(shop, hub, slow).Watch(t.Context(), "o1")
	if err != nil {
		t.Fatal(err)
	}
	if o := next(t, ch); o.Status != domain.OrderPending {
		t.Fatalf("first = %s, want the current state", o.Status)
	}

	advance(shop, domain.OrderAwaitingPayment)
	hub.Notify("o1")
	if o := next(t, ch); o.Status != domain.OrderAwaitingPayment {
		t.Fatalf("after event = %s", o.Status)
	}

	hub.Notify("o1") // an event that changed nothing we show
	nothing(t, ch, 100*time.Millisecond)

	// A payment changing is visible too, though the order itself didn't.
	shop.set(func(f *fakeShop) { f.payment = &domain.Payment{Status: domain.PaymentCharged} })
	hub.Notify("o1")
	next(t, ch)
}

func TestWatch_SecondReadCatchesAnEventThatArrivedEarly(t *testing.T) {
	shop, hub := newShop(), live.NewHub()
	ch, _ := service.NewWatcher(shop, hub, slow).Watch(t.Context(), "o1")
	next(t, ch)

	// shipments.shipped reaches the gateway; the order service applies it
	// a moment later.
	hub.Notify("o1")
	time.Sleep(5 * time.Millisecond)
	advance(shop, domain.OrderShipped)

	if o := next(t, ch); o.Status != domain.OrderShipped {
		t.Fatalf("got %s, want SHIPPED from the settle read", o.Status)
	}
}

func TestWatch_ResyncWithoutEvents_StopsForFinishedOrders(t *testing.T) {
	shop, hub := newShop(), live.NewHub()
	ch, _ := service.NewWatcher(shop, hub, fast).Watch(t.Context(), "o1")
	next(t, ch)

	advance(shop, domain.OrderDelivered) // no event: NATS was down
	if o := next(t, ch); o.Status != domain.OrderDelivered {
		t.Fatalf("resync got %s", o.Status)
	}
	before := shop.readCount()
	time.Sleep(200 * time.Millisecond) // ~6 resync periods
	if extra := shop.readCount() - before; extra != 0 {
		t.Errorf("a delivered order was polled %d more times", extra)
	}

	// Events still get through: a late refund on a finished order shows.
	shop.set(func(f *fakeShop) { f.payment = &domain.Payment{Status: domain.PaymentRefunded} })
	hub.Notify("o1")
	next(t, ch)
}

func TestWatch_NotYoursOrGone(t *testing.T) {
	shop, hub := newShop(), live.NewHub()
	shop.orderErr = domain.ErrNotFound
	if _, err := service.NewWatcher(shop, hub, slow).Watch(t.Context(), "o1"); err != domain.ErrNotFound {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
	if n := hub.Watching(); n != 0 {
		t.Errorf("a refused watch left %d subscriptions", n)
	}

	// The caller's token expires mid-watch: the watch ends.
	shop.orderErr = nil
	ch, _ := service.NewWatcher(shop, hub, slow).Watch(t.Context(), "o1")
	next(t, ch)
	shop.set(func(f *fakeShop) { f.orderErr = domain.ErrUnauthenticated })
	hub.Notify("o1")
	ended(t, ch)
}

func TestWatch_TransientErrorsAreRetried(t *testing.T) {
	shop, hub := newShop(), live.NewHub()
	ch, _ := service.NewWatcher(shop, hub, fast).Watch(t.Context(), "o1")
	next(t, ch)

	shop.set(func(f *fakeShop) { f.orderErr = domain.ErrUnavailable })
	hub.Notify("o1")
	nothing(t, ch, 80*time.Millisecond)

	shop.set(func(f *fakeShop) { f.orderErr = nil })
	advance(shop, domain.OrderConfirmed)
	if o := next(t, ch); o.Status != domain.OrderConfirmed {
		t.Fatalf("after recovery got %s", o.Status)
	}
}

func TestWatch_EndsWithContextAndUnsubscribes(t *testing.T) {
	shop, hub := newShop(), live.NewHub()
	ctx, cancel := context.WithCancel(t.Context())
	ch, _ := service.NewWatcher(shop, hub, slow).Watch(ctx, "o1")
	next(t, ch)
	cancel()
	ended(t, ch)
	if n := hub.Watching(); n != 0 {
		t.Errorf("Watching = %d after the client left", n)
	}

	short := slow
	short.MaxDuration = 50 * time.Millisecond
	ch, _ = service.NewWatcher(shop, hub, short).Watch(t.Context(), "o1")
	next(t, ch)
	ended(t, ch)
}
