package lifecycle

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"
)

type fakeServer struct {
	name     string
	serveErr error
	stop     chan struct{}
	shutdown atomic.Bool
}

func newFake(name string, serveErr error) *fakeServer {
	return &fakeServer{name: name, serveErr: serveErr, stop: make(chan struct{})}
}

func (f *fakeServer) Name() string { return f.name }

func (f *fakeServer) Serve() error {
	if f.serveErr != nil {
		return f.serveErr
	}
	<-f.stop
	return nil
}

func (f *fakeServer) Shutdown(context.Context) error {
	if f.shutdown.CompareAndSwap(false, true) {
		close(f.stop)
	}
	return nil
}

var discard = slog.New(slog.NewTextHandler(io.Discard, nil))

func TestRun_ShutsDownOnCancel(t *testing.T) {
	a, b := newFake("a", nil), newFake("b", nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error)
	go func() { done <- Run(ctx, discard, time.Second, a, b) }()

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
	if !a.shutdown.Load() || !b.shutdown.Load() {
		t.Error("not every server was shut down")
	}
}

func TestRun_OneFailureStopsAll(t *testing.T) {
	boom := errors.New("bind: address in use")
	healthy, broken := newFake("healthy", nil), newFake("broken", boom)

	err := Run(context.Background(), discard, time.Second, healthy, broken)

	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want %v", err, boom)
	}
	if !healthy.shutdown.Load() {
		t.Error("healthy server was not shut down")
	}
}
