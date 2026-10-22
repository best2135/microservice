package service_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/drew/microservice/internal/notification/adapter/repository/memory"
	"github.com/drew/microservice/internal/notification/core/domain"
	"github.com/drew/microservice/internal/notification/core/service"
)

type recordingSender struct {
	sent []domain.Notification
	err  error
}

func (s *recordingSender) Send(_ context.Context, n domain.Notification) error {
	if s.err != nil {
		return s.err
	}
	s.sent = append(s.sent, n)
	return nil
}

// directory is a fake customer service.
type directory struct {
	people map[string]domain.Recipient
	err    error
}

func (d directory) Lookup(_ context.Context, id string) (domain.Recipient, error) {
	if d.err != nil {
		return domain.Recipient{}, d.err
	}
	r, ok := d.people[id]
	if !ok {
		return domain.Recipient{}, domain.ErrNoRecipient
	}
	return r, nil
}

type fixedClock struct{}

func (fixedClock) Now() time.Time { return time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC) }

var (
	ctx       = context.Background()
	people    = directory{people: map[string]domain.Recipient{"alice": {Name: "Alice", Email: "alice@example.com"}}}
	confirmed = domain.Event{ID: "order.confirmed:o1", Kind: domain.KindOrderConfirmed, OrderID: "o1", CustomerID: "alice", AmountCents: 22550}
)

func TestHandleEvent(t *testing.T) {
	repo, sender := memory.New(), &recordingSender{}
	svc := service.New(repo, people, sender, fixedClock{})

	sent, err := svc.HandleEvent(ctx, confirmed)
	if err != nil || !sent {
		t.Fatalf("first delivery = %v, %v", sent, err)
	}
	if len(sender.sent) != 1 || sender.sent[0].Email != "alice@example.com" {
		t.Fatalf("sent = %+v", sender.sent)
	}
	// Redelivery: no second email.
	if sent, err := svc.HandleEvent(ctx, confirmed); err != nil || sent {
		t.Fatalf("redelivery = %v, %v; want skipped", sent, err)
	}
	if len(sender.sent) != 1 {
		t.Fatalf("sent %d times, want once", len(sender.sent))
	}
}

func TestHandleEvent_NoProfileIsInAppOnly(t *testing.T) {
	repo, sender := memory.New(), &recordingSender{}
	svc := service.New(repo, people, sender, fixedClock{})
	ev := confirmed
	ev.CustomerID = "stranger"
	if sent, err := svc.HandleEvent(ctx, ev); err != nil || !sent {
		t.Fatalf("got %v, %v", sent, err)
	}
	if len(sender.sent) != 0 {
		t.Fatal("emailed someone with no address on file")
	}
	if got, _ := repo.ListByCustomer(ctx, "stranger", 10); len(got) != 1 {
		t.Fatal("not recorded for the in-app list")
	}
}

func TestHandleEvent_TransientFailuresAreRetryable(t *testing.T) {
	repo := memory.New()
	down := service.New(repo, directory{err: errors.New("customer service unavailable")}, &recordingSender{}, fixedClock{})
	if _, err := down.HandleEvent(ctx, confirmed); err == nil {
		t.Fatal("want an error so the consumer retries")
	}
	sender := &recordingSender{err: errors.New("smtp down")}
	smtpDown := service.New(repo, people, sender, fixedClock{})
	if _, err := smtpDown.HandleEvent(ctx, confirmed); err == nil {
		t.Fatal("want an error so the consumer retries")
	}
	// Nothing was recorded, so the retry sends it.
	sender.err = nil
	if sent, err := smtpDown.HandleEvent(ctx, confirmed); err != nil || !sent {
		t.Fatalf("retry = %v, %v", sent, err)
	}
}

func TestLowStockGoesToAdmins(t *testing.T) {
	repo, sender := memory.New(), &recordingSender{}
	svc := service.New(repo, people, sender, fixedClock{})
	_, _ = svc.HandleEvent(ctx, domain.Event{ID: "low:kb", Kind: domain.KindLowStock, ProductID: "kb", ProductName: "Keyboard", Stock: 4, Threshold: 5})
	if len(sender.sent) != 1 {
		t.Fatal("admins weren't alerted")
	}
	if _, err := svc.ListAdminAlerts(ctx, domain.Actor{ID: "alice"}); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("customer read admin alerts: %v", err)
	}
	if got, _ := svc.ListAdminAlerts(ctx, domain.Actor{ID: "ops", Admin: true}); len(got) != 1 {
		t.Fatalf("admin alerts = %+v", got)
	}
}

func TestListNotifications(t *testing.T) {
	svc := service.New(memory.New(), people, &recordingSender{}, fixedClock{})
	_, _ = svc.HandleEvent(ctx, confirmed)

	if got, err := svc.ListNotifications(ctx, domain.Actor{ID: "alice"}, ""); err != nil || len(got) != 1 {
		t.Fatalf("own = %+v, %v", got, err)
	}
	if got, err := svc.ListNotifications(ctx, domain.Actor{ID: "boss", Admin: true}, "alice"); err != nil || len(got) != 1 {
		t.Fatalf("admin = %+v, %v", got, err)
	}
	if _, err := svc.ListNotifications(ctx, domain.Actor{ID: "bob"}, "alice"); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("other customer err = %v, want ErrForbidden", err)
	}
}
