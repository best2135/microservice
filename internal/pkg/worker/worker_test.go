package worker_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/drew/microservice/internal/pkg/worker"
)

func TestPeriodic(t *testing.T) {
	var rounds atomic.Int32
	w := worker.New("test", 5*time.Millisecond, slog.New(slog.NewTextHandler(io.Discard, nil)), func(context.Context) (bool, error) {
		if rounds.Add(1)%2 == 0 {
			return false, errors.New("flaky") // logged, not fatal
		}
		return rounds.Load() < 3, nil // "more" runs again without waiting
	})
	served := make(chan error, 1)
	go func() { served <- w.Serve() }()
	for deadline := time.Now().Add(2 * time.Second); rounds.Load() < 6; {
		if time.Now().After(deadline) {
			t.Fatalf("only %d rounds", rounds.Load())
		}
		time.Sleep(time.Millisecond)
	}
	if err := w.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := <-served; err != nil {
		t.Fatalf("Serve = %v", err)
	}
}
