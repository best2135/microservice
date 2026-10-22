// Package live fans "order X changed" signals out to the subscriptions
// watching X. It is in-memory and per replica: every gateway replica
// receives every event, so whichever replica holds a client's WebSocket can
// signal it.
package live

import (
	"sync"

	"github.com/drew/microservice/internal/gateway/core/port"
)

// Hub is a concurrency-safe registry of watchers per order.
type Hub struct {
	mu       sync.Mutex
	watchers map[string]map[chan struct{}]struct{}
}

var _ port.Changes = (*Hub)(nil)

func NewHub() *Hub {
	return &Hub{watchers: make(map[string]map[chan struct{}]struct{})}
}

// Subscribe registers a watcher for orderID. Each channel has room for one
// signal and Notify never blocks: a burst of events while the watcher is
// busy collapses into a single "go and look again".
func (h *Hub) Subscribe(orderID string) (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	h.mu.Lock()
	set := h.watchers[orderID]
	if set == nil {
		set = make(map[chan struct{}]struct{})
		h.watchers[orderID] = set
	}
	set[ch] = struct{}{}
	h.mu.Unlock()

	var once sync.Once
	return ch, func() {
		once.Do(func() {
			h.mu.Lock()
			defer h.mu.Unlock()
			delete(h.watchers[orderID], ch)
			if len(h.watchers[orderID]) == 0 {
				delete(h.watchers, orderID)
			}
		})
	}
}

// Notify signals every watcher of orderID. It reports how many there were
// (events for orders nobody is watching are the common case).
func (h *Hub) Notify(orderID string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.watchers[orderID] {
		select {
		case ch <- struct{}{}:
		default: // already signalled, not yet read
		}
	}
	return len(h.watchers[orderID])
}

// Watching returns the number of orders with at least one watcher.
func (h *Hub) Watching() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.watchers)
}
