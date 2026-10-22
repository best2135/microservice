package service_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/drew/microservice/internal/payment/adapter/provider"
	"github.com/drew/microservice/internal/payment/adapter/repository/memory"
	"github.com/drew/microservice/internal/payment/core/domain"
	"github.com/drew/microservice/internal/payment/core/service"
	"github.com/drew/microservice/internal/pkg/outbox"
)

type clock struct{}

func (clock) Now() time.Time { return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC) }

type rig struct {
	svc  *service.Service
	repo *memory.Repository
	fake *provider.Fake
}

func newRig() *rig {
	r := &rig{repo: memory.New(), fake: &provider.Fake{DeclineOverCents: 100_000}}
	r.svc = service.New(r.repo, r.fake, clock{})
	return r
}

func (r *rig) events(t *testing.T) []string {
	t.Helper()
	var out []string
	_, _ = r.repo.PublishPending(context.Background(), 100, func(_ context.Context, m outbox.Message) error {
		out = append(out, m.Subject)
		return nil
	})
	return out
}

var ctx = context.Background()

func TestHappyPath(t *testing.T) {
	r := newRig()
	if _, err := r.svc.RecordIntent(ctx, "o1", "alice", 5000); err != nil {
		t.Fatal(err)
	}
	p, err := r.svc.Charge(ctx, "o1")
	if err != nil || p.Status != domain.StatusCharged || p.ProviderRef == "" {
		t.Fatalf("charge = %+v, %v", p, err)
	}
	if !r.fake.Charged("o1") {
		t.Fatal("provider wasn't charged")
	}
	// Redeliveries change nothing.
	_, _ = r.svc.RecordIntent(ctx, "o1", "alice", 5000)
	if again, _ := r.svc.Charge(ctx, "o1"); again.ProviderRef != p.ProviderRef {
		t.Fatal("second charge produced a new reference")
	}
	if got := r.events(t); !slices.Equal(got, []string{"payments.succeeded"}) {
		t.Fatalf("outbox = %v", got)
	}
}

func TestDecline(t *testing.T) {
	r := newRig()
	_, _ = r.svc.RecordIntent(ctx, "o1", "alice", 200_000) // over the fake's limit
	p, err := r.svc.Charge(ctx, "o1")
	if err != nil || p.Status != domain.StatusDeclined || p.FailureReason == "" {
		t.Fatalf("charge = %+v, %v", p, err)
	}
	if got := r.events(t); !slices.Equal(got, []string{"payments.failed"}) {
		t.Fatalf("outbox = %v", got)
	}
}

func TestTransientFailureIsRetried(t *testing.T) {
	r := newRig()
	_, _ = r.svc.RecordIntent(ctx, "o1", "alice", 5000)
	r.fake.FailureRate = 1
	if _, err := r.svc.Charge(ctx, "o1"); !errors.Is(err, provider.ErrUnavailable) {
		t.Fatalf("err = %v, want the transient error (so the consumer retries)", err)
	}
	if p, _ := r.repo.FindByOrder(ctx, "o1"); p.Status != domain.StatusAwaitingStock {
		t.Fatalf("status = %s, want unchanged", p.Status)
	}
	r.fake.FailureRate = 0
	if p, err := r.svc.Charge(ctx, "o1"); err != nil || p.Status != domain.StatusCharged {
		t.Fatalf("retry = %+v, %v", p, err)
	}
}

func TestChargeBeforeIntent(t *testing.T) {
	if _, err := newRig().svc.Charge(ctx, "o1"); !errors.Is(err, domain.ErrIntentUnknown) {
		t.Fatalf("err = %v, want ErrIntentUnknown (retry until orders.placed arrives)", err)
	}
}

func TestCancel(t *testing.T) {
	t.Run("before the intent: tombstone, nothing is ever charged", func(t *testing.T) {
		r := newRig()
		if p, err := r.svc.Cancel(ctx, "o1"); err != nil || p.Status != domain.StatusCancelled {
			t.Fatalf("cancel = %+v, %v", p, err)
		}
		_, _ = r.svc.RecordIntent(ctx, "o1", "alice", 5000)
		if p, _ := r.svc.Charge(ctx, "o1"); p.Status != domain.StatusCancelled || r.fake.Charged("o1") {
			t.Fatalf("late intent was charged: %+v", p)
		}
	})

	t.Run("before charging: never charged", func(t *testing.T) {
		r := newRig()
		_, _ = r.svc.RecordIntent(ctx, "o1", "alice", 5000)
		if p, _ := r.svc.Cancel(ctx, "o1"); p.Status != domain.StatusCancelled {
			t.Fatalf("status = %s", p.Status)
		}
		if p, _ := r.svc.Charge(ctx, "o1"); r.fake.Charged("o1") || p.Status != domain.StatusCancelled {
			t.Fatal("charged after cancel")
		}
		if got := r.events(t); len(got) != 0 {
			t.Fatalf("outbox = %v", got)
		}
	})

	t.Run("after charging: refund, once", func(t *testing.T) {
		r := newRig()
		_, _ = r.svc.RecordIntent(ctx, "o1", "alice", 5000)
		_, _ = r.svc.Charge(ctx, "o1")
		_ = r.events(t)
		if p, err := r.svc.Cancel(ctx, "o1"); err != nil || p.Status != domain.StatusRefunded {
			t.Fatalf("cancel = %+v, %v", p, err)
		}
		_, _ = r.svc.Cancel(ctx, "o1") // redelivery
		if !r.fake.Refunded("o1") {
			t.Fatal("provider wasn't refunded")
		}
		if got := r.events(t); !slices.Equal(got, []string{"payments.refunded"}) {
			t.Fatalf("outbox = %v, want one refund", got)
		}
	})
}

// racingProvider cancels the order while the charge is "on the wire".
type racingProvider struct {
	*provider.Fake
	svc *service.Service
}

func (p *racingProvider) Charge(ctx context.Context, key, customer string, amount int64) (string, error) {
	if _, err := p.svc.Cancel(ctx, key); err != nil {
		panic(err)
	}
	return p.Fake.Charge(ctx, key, customer, amount)
}

func TestCancelDuringCharge_Refunds(t *testing.T) {
	repo, fake := memory.New(), &provider.Fake{}
	racing := &racingProvider{Fake: fake}
	svc := service.New(repo, racing, clock{})
	racing.svc = service.New(repo, fake, clock{}) // the "other worker" handling orders.cancelled

	_, _ = svc.RecordIntent(ctx, "o1", "alice", 5000)
	p, err := svc.Charge(ctx, "o1")
	if err != nil || p.Status != domain.StatusRefunded {
		t.Fatalf("got %+v, %v; want REFUNDED: the charge lost the race to a cancel", p, err)
	}
	if !fake.Refunded("o1") {
		t.Fatal("money kept for a cancelled order")
	}
}

func TestGet_Visibility(t *testing.T) {
	r := newRig()
	_, _ = r.svc.RecordIntent(ctx, "o1", "alice", 5000)
	if _, err := r.svc.Get(ctx, domain.Actor{ID: "alice"}, "o1"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.svc.Get(ctx, domain.Actor{ID: "ops", Admin: true}, "o1"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.svc.Get(ctx, domain.Actor{ID: "bob"}, "o1"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("stranger err = %v", err)
	}
}
