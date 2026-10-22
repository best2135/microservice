package outbox

import (
	"context"
	"slices"
	"sync"
)

// Memory is an in-process outbox for repositories that keep their data in
// memory. Append from inside the repository's own critical section, so a
// change and its events become visible together.
type Memory struct {
	mu      sync.Mutex
	pending []Message
	seen    map[string]bool // every message ID ever appended
}

var _ Store = (*Memory)(nil)

// Append queues msgs; IDs seen before are skipped.
func (m *Memory) Append(msgs ...Message) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.seen == nil {
		m.seen = make(map[string]bool)
	}
	for _, msg := range msgs {
		if !m.seen[msg.ID] {
			m.seen[msg.ID] = true
			m.pending = append(m.pending, msg)
		}
	}
}

// PublishPending implements Store. The lock isn't held while publishing, so
// Appends aren't blocked by a slow broker; only the relay removes messages,
// so the batch can't change underneath it.
func (m *Memory) PublishPending(ctx context.Context, limit int, publish func(context.Context, Message) error) (int, error) {
	m.mu.Lock()
	batch := slices.Clone(m.pending[:min(limit, len(m.pending))])
	m.mu.Unlock()

	n := 0
	var err error
	for _, msg := range batch {
		if err = publish(ctx, msg); err != nil {
			break
		}
		n++
	}
	m.mu.Lock()
	m.pending = m.pending[n:]
	m.mu.Unlock()
	return n, err
}
