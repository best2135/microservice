package outbox_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	metricnoop "go.opentelemetry.io/otel/metric/noop"

	"github.com/drew/microservice/internal/pkg/outbox"
)

// fakeStore is a minimal outbox.Store over a slice.
type fakeStore struct {
	mu      sync.Mutex
	pending []outbox.Message
}

func (s *fakeStore) PublishPending(ctx context.Context, limit int, publish func(context.Context, outbox.Message) error) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for n < len(s.pending) && n < limit {
		if err := publish(ctx, s.pending[n]); err != nil {
			s.pending = s.pending[n:]
			return n, err
		}
		n++
	}
	s.pending = s.pending[n:]
	return n, nil
}

func (s *fakeStore) len() int { s.mu.Lock(); defer s.mu.Unlock(); return len(s.pending) }

type fakePublisher struct {
	mu   sync.Mutex
	down bool
	got  []string
}

func (p *fakePublisher) Publish(_ context.Context, m outbox.Message) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.down {
		return errors.New("broker unavailable")
	}
	p.got = append(p.got, m.ID)
	return nil
}

func (p *fakePublisher) setDown(v bool) { p.mu.Lock(); p.down = v; p.mu.Unlock() }
func (p *fakePublisher) ids() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.got...)
}

func run(t *testing.T, store outbox.Store, pub outbox.Publisher) {
	t.Helper()
	r, err := outbox.NewRelay(store, pub, slog.New(slog.NewTextHandler(io.Discard, nil)), metricnoop.NewMeterProvider(),
		outbox.RelayConfig{Interval: 5 * time.Millisecond, Batch: 2})
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = r.Serve() }()
	t.Cleanup(func() { _ = r.Shutdown(context.Background()) })
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !cond(); {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func msgs(ids ...string) []outbox.Message {
	out := make([]outbox.Message, len(ids))
	for i, id := range ids {
		out[i] = outbox.Message{ID: id, Subject: "s", CreatedAt: time.Now()}
	}
	return out
}

func TestRelay_PublishesInOrderAcrossBatches(t *testing.T) {
	store, pub := &fakeStore{pending: msgs("a", "b", "c", "d", "e")}, &fakePublisher{}
	run(t, store, pub)
	waitFor(t, func() bool { return store.len() == 0 })
	if got := pub.ids(); len(got) != 5 || got[0] != "a" || got[4] != "e" {
		t.Fatalf("published %v, want a..e in order", got)
	}
}

func TestRelay_KeepsMessagesWhileBrokerIsDown(t *testing.T) {
	store, pub := &fakeStore{pending: msgs("a", "b")}, &fakePublisher{down: true}
	run(t, store, pub)
	time.Sleep(50 * time.Millisecond)
	if store.len() != 2 {
		t.Fatalf("pending = %d while broker down, want 2", store.len())
	}
	pub.setDown(false) // broker is back
	waitFor(t, func() bool { return store.len() == 0 })
	if got := pub.ids(); len(got) != 2 {
		t.Fatalf("published %v", got)
	}
}

func TestRelay_ShutdownStopsPolling(t *testing.T) {
	r, err := outbox.NewRelay(&fakeStore{}, &fakePublisher{}, slog.New(slog.NewTextHandler(io.Discard, nil)), metricnoop.NewMeterProvider(), outbox.RelayConfig{})
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- r.Serve() }()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := r.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-served; err != nil {
		t.Fatalf("Serve = %v, want nil after Shutdown", err)
	}
}
