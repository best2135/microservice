package graphql

import (
	"context"
	"sync"
	"time"

	"github.com/drew/microservice/internal/gateway/core/domain"
	"github.com/drew/microservice/internal/gateway/core/port"
)

// The N+1 problem: a query for 20 orders with 3 items each, asking for each
// item's product, would make 60 product calls if every OrderItem.product
// resolver fetched its own. gqlgen runs those resolvers concurrently, so a
// DataLoader can wait a moment, collect every ID asked for, and fetch them
// all in one batch: 1 call instead of 60.
//
// Loaders live for one response (one query, or one event of a
// subscription), so they double as a cache that can never be stale for
// longer than that.

// batchWait is how long the first Load waits for others to join its batch.
const batchWait = 2 * time.Millisecond

type loadersKey struct{}

type loaders struct {
	products *productLoader
	notes    func() ([]domain.Notification, error)
}

func newLoaders(ctx context.Context, shop port.Shop) *loaders {
	return &loaders{
		products: &productLoader{fetch: shop.ProductsByID, calls: map[string]*productCall{}},
		notes:    sync.OnceValues(func() ([]domain.Notification, error) { return shop.Notifications(ctx) }),
	}
}

// withLoaders gives ctx fresh loaders; the server does this per response.
func withLoaders(ctx context.Context, shop port.Shop) context.Context {
	return context.WithValue(ctx, loadersKey{}, newLoaders(ctx, shop))
}

// loadersFrom returns the response's loaders (fresh, unshared ones if there
// are none, e.g. in a test calling a resolver directly).
func loadersFrom(ctx context.Context, shop port.Shop) *loaders {
	if l, ok := ctx.Value(loadersKey{}).(*loaders); ok {
		return l
	}
	return newLoaders(ctx, shop)
}

func (l *loaders) product(ctx context.Context, id string) (*domain.Product, error) {
	return l.products.load(ctx, id)
}

// notifications fetches the caller's notifications once per response.
func (l *loaders) notifications(context.Context) ([]domain.Notification, error) {
	return l.notes()
}

// productLoader batches product lookups into ProductsByID calls.
type productLoader struct {
	fetch   func(context.Context, []string) (map[string]domain.Product, error)
	mu      sync.Mutex
	calls   map[string]*productCall // every ID asked for, done or pending
	pending []string                // IDs waiting for the next batch
}

type productCall struct {
	done    chan struct{}
	product domain.Product
	found   bool
	err     error
}

func (l *productLoader) load(ctx context.Context, id string) (*domain.Product, error) {
	l.mu.Lock()
	c, ok := l.calls[id]
	if !ok {
		c = &productCall{done: make(chan struct{})}
		l.calls[id] = c
		l.pending = append(l.pending, id)
		if len(l.pending) == 1 {
			// The first caller's context (its token, its trace) makes the call.
			time.AfterFunc(batchWait, func() { l.flush(ctx) })
		}
	}
	l.mu.Unlock()

	select {
	case <-c.done:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if c.err != nil || !c.found {
		return nil, c.err
	}
	p := c.product
	return &p, nil
}

func (l *productLoader) flush(ctx context.Context) {
	l.mu.Lock()
	ids := l.pending
	l.pending = nil
	calls := make([]*productCall, len(ids))
	for i, id := range ids {
		calls[i] = l.calls[id]
	}
	l.mu.Unlock()

	products, err := l.fetch(ctx, ids)
	for i, id := range ids {
		c := calls[i]
		c.product, c.found = products[id]
		c.err = err
		close(c.done)
	}
}
