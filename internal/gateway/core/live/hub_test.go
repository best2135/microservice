package live_test

import (
	"testing"

	"github.com/drew/microservice/internal/gateway/core/live"
)

func TestNotifyReachesOnlyThatOrdersWatchers(t *testing.T) {
	h := live.NewHub()
	a1, stopA1 := h.Subscribe("A")
	a2, _ := h.Subscribe("A")
	b, _ := h.Subscribe("B")

	if n := h.Notify("A"); n != 2 {
		t.Fatalf("Notify(A) reached %d, want 2", n)
	}
	for i, ch := range []<-chan struct{}{a1, a2} {
		select {
		case <-ch:
		default:
			t.Errorf("watcher %d of A got no signal", i)
		}
	}
	select {
	case <-b:
		t.Error("B was signalled for A's event")
	default:
	}

	stopA1()
	stopA1() // idempotent
	if n := h.Notify("A"); n != 1 {
		t.Errorf("after stop: reached %d, want 1", n)
	}
	if n := h.Notify("nobody"); n != 0 {
		t.Errorf("unwatched order reached %d", n)
	}
}

func TestSignalsCoalesce(t *testing.T) {
	h := live.NewHub()
	ch, stop := h.Subscribe("A")
	for range 100 { // never blocks, however slow the reader
		h.Notify("A")
	}
	<-ch
	select {
	case <-ch:
		t.Error("100 events left more than one pending signal")
	default:
	}
	stop()
	if n := h.Watching(); n != 0 {
		t.Errorf("Watching = %d after the last stop, want 0", n)
	}
}
