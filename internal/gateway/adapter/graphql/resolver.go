// Package graphql is the gateway's GraphQL API (gqlgen, schema-first). The
// schema is schema.graphqls; generated.go and models_gen.go are generated
// (`make graphql`); the *.resolvers.go files hold the hand-written field
// resolvers, which gqlgen keeps when it regenerates.
package graphql

import (
	"context"
	"errors"

	"go.opentelemetry.io/otel/metric"

	"github.com/drew/microservice/internal/gateway/core/domain"
	"github.com/drew/microservice/internal/gateway/core/port"
	"github.com/drew/microservice/internal/gateway/core/service"
)

// Resolver is the root of the resolver tree: its dependencies are shared by
// every request.
type Resolver struct {
	Shop    port.Shop
	Watcher *service.Watcher
	// Subscriptions counts live orderUpdated subscriptions (may be nil).
	Subscriptions metric.Int64UpDownCounter
}

func (r *Resolver) subscriptionStarted(ctx context.Context) {
	if r.Subscriptions != nil {
		r.Subscriptions.Add(context.WithoutCancel(ctx), 1)
	}
}

func (r *Resolver) subscriptionEnded(ctx context.Context) {
	if r.Subscriptions != nil {
		r.Subscriptions.Add(context.WithoutCancel(ctx), -1)
	}
}

// ptr adapts a (value, error) call to gqlgen's (*value, error).
func ptr[T any](v T, err error) (*T, error) {
	if err != nil {
		return nil, err
	}
	return &v, nil
}

// optional is ptr for nullable fields: not found is null, not an error.
func optional[T any](v T, err error) (*T, error) {
	if errors.Is(err, domain.ErrNotFound) {
		return nil, nil
	}
	return ptr(v, err)
}

// ptrs adapts a (slice, error) call to gqlgen's ([]*elem, error).
func ptrs[T any](vs []T, err error) ([]*T, error) {
	if err != nil {
		return nil, err
	}
	out := make([]*T, len(vs))
	for i := range vs {
		out[i] = &vs[i]
	}
	return out, nil
}

func deref[T any](p *T) T {
	var zero T
	if p == nil {
		return zero
	}
	return *p
}
