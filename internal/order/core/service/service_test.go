package service_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/drew/microservice/internal/order/adapter/repository/memory"
	"github.com/drew/microservice/internal/order/core/domain"
	"github.com/drew/microservice/internal/order/core/port"
	"github.com/drew/microservice/internal/order/core/service"
	"github.com/drew/microservice/internal/pkg/outbox"
)

// ---- test doubles for the driven ports ------------------------------------

type fakeInventory struct {
	products   map[string]domain.ProductQuote
	err        error
	priceCalls int
}

func (f *fakeInventory) GetProducts(_ context.Context, ids []string) (map[string]domain.ProductQuote, error) {
	if f.err != nil {
		return nil, f.err
	}
	f.priceCalls++
	out := map[string]domain.ProductQuote{}
	for _, id := range ids {
		p, ok := f.products[id]
		if !ok {
			return nil, domain.ErrProductNotFound
		}
		out[id] = p
	}
	return out, nil
}

type fakeCustomers struct{ err error }

var home = domain.Address{Name: "Cust One", Line1: "1 Main St", City: "Berlin", PostalCode: "10115", Country: "DE"}

func (f *fakeCustomers) ShippingAddress(context.Context, string) (domain.Address, error) {
	return home, f.err
}

// conflictingRepo makes the next n Updates fail with ErrConflict, as if
// another worker had saved the order first.
type conflictingRepo struct {
	*memory.OrderRepository
	mu        sync.Mutex
	conflicts int
	createErr error
}

func (r *conflictingRepo) Create(ctx context.Context, o domain.Order, evs ...domain.Event) error {
	if r.createErr != nil {
		return r.createErr
	}
	return r.OrderRepository.Create(ctx, o, evs...)
}

func (r *conflictingRepo) Update(ctx context.Context, o domain.Order, release bool, evs ...domain.Event) error {
	r.mu.Lock()
	if r.conflicts > 0 {
		r.conflicts--
		r.mu.Unlock()
		return domain.ErrConflict
	}
	r.mu.Unlock()
	return r.OrderRepository.Update(ctx, o, release, evs...)
}

type seqIDs struct{ n int }

func (s *seqIDs) NewID() string { s.n++; return "order-" + string(rune('0'+s.n)) }

func (s *seqIDs) IDFor(parts ...string) string { return "keyed-" + strings.Join(parts, "/") }

type fixedClock struct{ t time.Time }

func (c *fixedClock) Now() time.Time { return c.t }

// ---- harness ---------------------------------------------------------------

type harness struct {
	svc   *service.Service
	inv   *fakeInventory
	cust  *fakeCustomers
	repo  *conflictingRepo
	clock *fixedClock
}

var t0 = time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)

var (
	owner    = domain.Actor{ID: "cust-1"}
	stranger = domain.Actor{ID: "cust-2"}
	admin    = domain.Actor{ID: "staff", Admin: true}
)

func newHarness() *harness {
	h := &harness{
		inv: &fakeInventory{products: map[string]domain.ProductQuote{
			"kb":    {ID: "kb", Name: "Keyboard", PriceCents: 10000},
			"mouse": {ID: "mouse", Name: "Mouse", PriceCents: 2500},
		}},
		cust:  &fakeCustomers{},
		repo:  &conflictingRepo{OrderRepository: memory.NewOrderRepository()},
		clock: &fixedClock{t0},
	}
	h.svc = service.New(service.Deps{
		Orders: h.repo, Coupons: h.repo, Inventory: h.inv, Customers: h.cust, IDs: &seqIDs{}, Clock: h.clock,
	})
	return h
}

// events returns the subjects waiting in the outbox (and drains it).
func (h *harness) events(t *testing.T) []string {
	t.Helper()
	var subjects []string
	if _, err := h.repo.PublishPending(context.Background(), 100, func(_ context.Context, m outbox.Message) error {
		subjects = append(subjects, m.Subject)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return subjects
}

func (h *harness) place(t *testing.T) domain.Order {
	t.Helper()
	o, err := h.svc.CreateOrder(context.Background(), validInput())
	if err != nil {
		t.Fatal(err)
	}
	return o
}

func (h *harness) status(t *testing.T, id string) domain.Order {
	t.Helper()
	o, err := h.repo.FindByID(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return o
}

func validInput() port.CreateOrderInput {
	return port.CreateOrderInput{
		CustomerID: owner.ID,
		Lines:      []domain.Line{{ProductID: "kb", Quantity: 1}, {ProductID: "mouse", Quantity: 2}},
	}
}

// ---- placing ----------------------------------------------------------------

func TestCreateOrder_StartsTheSaga(t *testing.T) {
	h := newHarness()
	o := h.place(t)

	if o.Status != domain.StatusPending || o.ShippingAddress != home || o.TotalCents() != 15000 {
		t.Errorf("order = %+v", o)
	}
	if h.inv.priceCalls != 1 {
		t.Errorf("pricing took %d calls, want 1 batch call", h.inv.priceCalls)
	}
	if got := h.events(t); !slices.Equal(got, []string{"orders.placed"}) {
		t.Errorf("outbox = %v, want one orders.placed", got)
	}
}

func TestCreateOrder_Failures(t *testing.T) {
	tests := []struct {
		name    string
		input   port.CreateOrderInput
		setup   func(*harness)
		wantErr error
	}{
		{"invalid input", port.CreateOrderInput{Lines: validInput().Lines}, nil, domain.ErrInvalidArgument},
		{"no shipping address", validInput(), func(h *harness) { h.cust.err = domain.ErrNoShippingAddress }, domain.ErrNoShippingAddress},
		{"customer service down", validInput(), func(h *harness) { h.cust.err = domain.ErrCustomerUnavailable }, domain.ErrCustomerUnavailable},
		{"unknown product", port.CreateOrderInput{CustomerID: "c", Lines: []domain.Line{{ProductID: "ghost", Quantity: 1}}}, nil, domain.ErrProductNotFound},
		{"inventory down while pricing", validInput(), func(h *harness) { h.inv.err = domain.ErrInventoryUnavailable }, domain.ErrInventoryUnavailable},
		{"unknown coupon", withCode(validInput(), "NOPE"), nil, domain.ErrCouponInvalid},
		{"save fails", validInput(), func(h *harness) { h.repo.createErr = errors.New("db down") }, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness()
			if tt.setup != nil {
				tt.setup(h)
			}
			_, err := h.svc.CreateOrder(context.Background(), tt.input)
			if err == nil || (tt.wantErr != nil && !errors.Is(err, tt.wantErr)) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
			if got := h.events(t); len(got) != 0 {
				t.Errorf("failed order published %v", got)
			}
		})
	}
}

func withCode(in port.CreateOrderInput, code string) port.CreateOrderInput {
	in.CouponCode = code
	return in
}

func TestCreateOrder_Coupon(t *testing.T) {
	ctx := context.Background()
	h := newHarness()
	if _, err := h.svc.CreateCoupon(ctx, admin, domain.CouponInput{
		Code: "save10", PercentOff: 10, ExpiresAt: t0.Add(time.Hour), MaxRedemptions: 1,
	}); err != nil {
		t.Fatal(err)
	}

	o, err := h.svc.CreateOrder(ctx, withCode(validInput(), " Save10 "))
	if err != nil {
		t.Fatal(err)
	}
	if o.Discount != (domain.Discount{CouponCode: "SAVE10", Cents: 1500}) || o.TotalCents() != 13500 {
		t.Fatalf("discount %+v, total %d", o.Discount, o.TotalCents())
	}
	if _, err := h.svc.CreateOrder(ctx, withCode(validInput(), "SAVE10")); !errors.Is(err, domain.ErrCouponExhausted) {
		t.Fatalf("second use err = %v, want ErrCouponExhausted", err)
	}

	// The order fails: its redemption comes back, so someone else can use it.
	if _, _, err := h.svc.HandleSagaEvent(ctx, o.ID, domain.SagaEvent{Kind: domain.StockRejected, Reason: domain.ReasonOutOfStock}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.CreateOrder(ctx, withCode(validInput(), "SAVE10")); err != nil {
		t.Fatalf("reuse after failure: %v", err)
	}
}

func TestCoupons_AdminOnly(t *testing.T) {
	h := newHarness()
	in := domain.CouponInput{Code: "X10", PercentOff: 10, ExpiresAt: t0.Add(time.Hour), MaxRedemptions: 1}
	if _, err := h.svc.CreateCoupon(context.Background(), owner, in); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("customer create err = %v", err)
	}
	if _, err := h.svc.ListCoupons(context.Background(), owner); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("customer list err = %v", err)
	}
}

// ---- the saga ----------------------------------------------------------------

func TestSaga_HappyPath(t *testing.T) {
	ctx := context.Background()
	h := newHarness()
	o := h.place(t)
	_ = h.events(t)

	steps := []struct {
		kind   domain.SagaEventKind
		status domain.Status
		emits  []string
	}{
		{domain.StockReserved, domain.StatusAwaitingPayment, nil},
		{domain.PaymentSucceeded, domain.StatusConfirmed, []string{"orders.confirmed"}},
		{domain.Shipped, domain.StatusShipped, nil},
		{domain.Delivered, domain.StatusDelivered, nil},
	}
	for _, s := range steps {
		_, out, err := h.svc.HandleSagaEvent(ctx, o.ID, domain.SagaEvent{Kind: s.kind})
		if err != nil || out != domain.Applied {
			t.Fatalf("%s: %s, %v", s.kind, out, err)
		}
		if got := h.status(t, o.ID).Status; got != s.status {
			t.Fatalf("after %s: status %s, want %s", s.kind, got, s.status)
		}
		if got := h.events(t); !slices.Equal(got, s.emits) {
			t.Fatalf("after %s: outbox %v, want %v", s.kind, got, s.emits)
		}
	}
}

func TestSaga_FailureAndDuplicates(t *testing.T) {
	ctx := context.Background()
	h := newHarness()
	o := h.place(t)
	_ = h.events(t)
	declined := domain.SagaEvent{Kind: domain.PaymentFailed, Reason: domain.ReasonPaymentDeclined}

	if _, out, _ := h.svc.HandleSagaEvent(ctx, o.ID, declined); out != domain.Applied {
		t.Fatalf("first = %s", out)
	}
	if got := h.status(t, o.ID); got.Status != domain.StatusFailed || got.FailureReason != domain.ReasonPaymentDeclined {
		t.Fatalf("order = %+v", got)
	}
	if _, out, _ := h.svc.HandleSagaEvent(ctx, o.ID, declined); out != domain.Stale {
		t.Fatalf("redelivery = %s, want stale", out)
	}
	if got := h.events(t); !slices.Equal(got, []string{"orders.failed"}) {
		t.Fatalf("outbox = %v, want exactly one orders.failed", got)
	}
}

func TestSaga_RetriesOnConflict(t *testing.T) {
	ctx := context.Background()
	h := newHarness()
	o := h.place(t)
	h.repo.conflicts = 2 // another worker wins twice; the third try succeeds

	_, out, err := h.svc.HandleSagaEvent(ctx, o.ID, domain.SagaEvent{Kind: domain.StockReserved})
	if err != nil || out != domain.Applied {
		t.Fatalf("got %s, %v", out, err)
	}

	h.repo.conflicts = 10 // never resolves
	if _, _, err := h.svc.HandleSagaEvent(ctx, o.ID, domain.SagaEvent{Kind: domain.PaymentSucceeded}); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("persistent conflict err = %v, want ErrConflict (the consumer retries later)", err)
	}
}

func TestSaga_UnknownOrder(t *testing.T) {
	if _, _, err := newHarness().svc.HandleSagaEvent(context.Background(), "ghost", domain.SagaEvent{Kind: domain.StockReserved}); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

// ---- reading and cancelling ------------------------------------------------------

func TestGetOrder(t *testing.T) {
	h := newHarness()
	ctx := context.Background()
	created := h.place(t)

	for _, a := range []domain.Actor{owner, admin} {
		if got, err := h.svc.GetOrder(ctx, a, created.ID); err != nil || got.ID != created.ID {
			t.Fatalf("GetOrder as %+v = %+v, %v", a, got, err)
		}
	}
	for _, a := range []domain.Actor{stranger, {}} {
		if _, err := h.svc.GetOrder(ctx, a, created.ID); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("GetOrder as %+v err = %v, want ErrNotFound", a, err)
		}
	}
	if _, err := h.svc.GetOrder(ctx, owner, ""); !errors.Is(err, domain.ErrInvalidArgument) {
		t.Errorf("empty id err = %v", err)
	}
}

func TestListOrders(t *testing.T) {
	h := newHarness()
	ctx := context.Background()
	first := h.place(t)
	h.clock.t = t0.Add(time.Minute)
	second := h.place(t)

	got, err := h.svc.ListOrders(ctx, owner, 0)
	if err != nil || len(got) != 2 || got[0].ID != second.ID || got[1].ID != first.ID {
		t.Fatalf("ListOrders = %v, %v; want newest first", got, err)
	}
	if got, err := h.svc.ListOrders(ctx, owner, 1); err != nil || len(got) != 1 || got[0].ID != second.ID {
		t.Fatalf("limit 1 = %v, %v", got, err)
	}
	if got, err := h.svc.ListOrders(ctx, stranger, 10); err != nil || len(got) != 0 {
		t.Fatalf("stranger sees %v, %v", got, err)
	}
	if _, err := h.svc.ListOrders(ctx, domain.Actor{}, 10); !errors.Is(err, domain.ErrInvalidArgument) {
		t.Errorf("anonymous err = %v", err)
	}
}

func TestCancelOrder(t *testing.T) {
	ctx := context.Background()

	for _, at := range []domain.SagaEventKind{"", domain.StockReserved, domain.PaymentSucceeded} {
		t.Run("from after "+string(at), func(t *testing.T) {
			h := newHarness()
			o := h.place(t)
			if at != "" {
				_, _, _ = h.svc.HandleSagaEvent(ctx, o.ID, domain.SagaEvent{Kind: at})
			}
			_ = h.events(t)
			got, err := h.svc.CancelOrder(ctx, owner, o.ID)
			if err != nil || got.Status != domain.StatusCancelled {
				t.Fatalf("cancel = %+v, %v", got, err)
			}
			if ev := h.events(t); !slices.Equal(ev, []string{"orders.cancelled"}) {
				t.Fatalf("outbox = %v", ev)
			}
		})
	}

	t.Run("not once shipped", func(t *testing.T) {
		h := newHarness()
		o := h.place(t)
		_, _, _ = h.svc.HandleSagaEvent(ctx, o.ID, domain.SagaEvent{Kind: domain.Shipped})
		if _, err := h.svc.CancelOrder(ctx, owner, o.ID); !errors.Is(err, domain.ErrInvalidState) {
			t.Fatalf("err = %v, want ErrInvalidState", err)
		}
	})

	t.Run("strangers can't, admins can", func(t *testing.T) {
		h := newHarness()
		o := h.place(t)
		if _, err := h.svc.CancelOrder(ctx, stranger, o.ID); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("stranger err = %v", err)
		}
		if _, err := h.svc.CancelOrder(ctx, admin, o.ID); err != nil {
			t.Fatalf("admin: %v", err)
		}
	})

	t.Run("twice is rejected", func(t *testing.T) {
		h := newHarness()
		o := h.place(t)
		_, _ = h.svc.CancelOrder(ctx, owner, o.ID)
		if _, err := h.svc.CancelOrder(ctx, owner, o.ID); !errors.Is(err, domain.ErrInvalidState) {
			t.Fatalf("err = %v, want ErrInvalidState", err)
		}
	})

	t.Run("retries a conflicting save", func(t *testing.T) {
		h := newHarness()
		o := h.place(t)
		h.repo.conflicts = 1
		if _, err := h.svc.CancelOrder(ctx, owner, o.ID); err != nil {
			t.Fatalf("cancel: %v", err)
		}
	})
}

func TestCreateOrder_IdempotencyKey(t *testing.T) {
	ctx := context.Background()
	h := newHarness()
	in := validInput()
	in.IdempotencyKey = "checkout-42"

	first, err := h.svc.CreateOrder(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	again, err := h.svc.CreateOrder(ctx, in) // the client retried
	if err != nil || again.ID != first.ID {
		t.Fatalf("retry = %+v, %v; want the same order %s", again, err, first.ID)
	}
	if got := h.events(t); len(got) != 1 {
		t.Fatalf("outbox = %v, want one orders.placed", got)
	}
	in.IdempotencyKey = "checkout-43"
	if other, _ := h.svc.CreateOrder(ctx, in); other.ID == first.ID {
		t.Fatal("a new key reused the order")
	}
}
