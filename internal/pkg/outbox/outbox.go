// Package outbox implements the transactional outbox pattern.
//
// A service that must change its database AND publish an event can't do both
// atomically: the broker isn't part of the database transaction. So instead
// of publishing directly, it writes the event to an outbox table in the same
// transaction as the business change. A Relay then publishes pending rows to
// the broker and deletes them once the broker has accepted them.
//
//	request ─▶ BEGIN; UPDATE orders …; INSERT INTO outbox …; COMMIT
//	Relay   ─▶ SELECT … FROM outbox ─▶ publish ─▶ DELETE FROM outbox
//
// Either both the change and the event are stored, or neither is. If the
// broker is down, events wait in the outbox. If the relay crashes after
// publishing but before deleting, the event is published again, so delivery
// is at-least-once and consumers must be idempotent.
package outbox

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
)

// Message is one event waiting to be published.
type Message struct {
	// ID is unique per event and doubles as the broker's de-duplication key.
	ID      string
	Subject string
	Payload []byte
	// Headers carry metadata such as the W3C traceparent of the request that
	// produced the event, so the trace continues through the broker.
	Headers   map[string]string
	CreatedAt time.Time
}

// Store is implemented by the repository that owns the outbox table.
type Store interface {
	// PublishPending hands up to limit pending messages, oldest first, to
	// publish one at a time and removes each one that publish accepts. It
	// stops at the first publish error and returns how many were published.
	PublishPending(ctx context.Context, limit int, publish func(context.Context, Message) error) (int, error)
}

// Publisher sends one message to the broker and returns once it is stored.
type Publisher interface {
	Publish(ctx context.Context, msg Message) error
}

// Preparer is optionally implemented by a Publisher that must set up its
// destination (e.g. create a stream) before consumers can attach. The relay
// calls it on start, retrying until it succeeds.
type Preparer interface {
	Prepare(ctx context.Context) error
}

// Relay polls a Store and forwards its messages to a Publisher. It implements
// lifecycle.Server, so it starts and stops with the service's other servers.
type Relay struct {
	store     Store
	publisher Publisher
	logger    *slog.Logger
	interval  time.Duration
	batch     int

	published metric.Int64Counter
	lag       metric.Float64Histogram

	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
	once   sync.Once
}

// RelayConfig tunes the relay. Zero values pick the defaults.
type RelayConfig struct {
	Interval time.Duration // idle poll interval, default 200ms
	Batch    int           // messages per poll, default 100
}

// NewRelay builds a relay. Its metrics: outbox.published (counter) and
// outbox.lag (seconds from commit to broker acknowledgement).
func NewRelay(store Store, publisher Publisher, logger *slog.Logger, mp metric.MeterProvider, cfg RelayConfig) (*Relay, error) {
	if cfg.Interval <= 0 {
		cfg.Interval = 200 * time.Millisecond
	}
	if cfg.Batch <= 0 {
		cfg.Batch = 100
	}
	meter := mp.Meter("github.com/drew/microservice/internal/pkg/outbox")
	published, err := meter.Int64Counter("outbox.published",
		metric.WithDescription("Outbox messages published to the broker."), metric.WithUnit("{message}"))
	if err != nil {
		return nil, err
	}
	lag, err := meter.Float64Histogram("outbox.lag",
		metric.WithDescription("Time from writing an outbox message to the broker accepting it."), metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 300))
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Relay{
		store: store, publisher: publisher, logger: logger, interval: cfg.Interval, batch: cfg.Batch,
		published: published, lag: lag,
		ctx: ctx, cancel: cancel, done: make(chan struct{}),
	}, nil
}

func (r *Relay) Name() string { return "outbox relay" }

// Serve publishes until Shutdown. Publish failures (broker down) are retried
// on the next tick; the messages stay safely in the outbox meanwhile.
func (r *Relay) Serve() error {
	defer close(r.done)
	r.prepare()
	failing := false
	for {
		n, err := r.store.PublishPending(r.ctx, r.batch, r.publishOne)
		switch {
		case r.ctx.Err() != nil:
			return nil
		case err != nil && !failing:
			failing = true // log once per outage, not once per tick
			r.logger.Warn("outbox: publishing paused, will retry", slog.Any("error", err))
		case err == nil && failing:
			failing = false
			r.logger.Info("outbox: publishing resumed")
		}
		if err == nil && n == r.batch {
			continue // more waiting: drain without sleeping
		}
		select {
		case <-r.ctx.Done():
			return nil
		case <-time.After(r.interval):
		}
	}
}

func (r *Relay) prepare() {
	p, ok := r.publisher.(Preparer)
	if !ok {
		return
	}
	for wait := 500 * time.Millisecond; ; wait = min(wait*2, 10*time.Second) {
		err := p.Prepare(r.ctx)
		if err == nil || r.ctx.Err() != nil {
			return
		}
		r.logger.Warn("outbox: broker not ready, will retry", slog.Any("error", err))
		select {
		case <-r.ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

func (r *Relay) publishOne(ctx context.Context, msg Message) error {
	// Resume the trace of the request that wrote the message.
	ctx = otel.GetTextMapPropagator().Extract(ctx, propagation.MapCarrier(msg.Headers))
	if err := r.publisher.Publish(ctx, msg); err != nil {
		return err
	}
	subject := metric.WithAttributes(attribute.String("messaging.destination.name", msg.Subject))
	r.published.Add(ctx, 1, subject)
	if !msg.CreatedAt.IsZero() {
		r.lag.Record(ctx, time.Since(msg.CreatedAt).Seconds(), subject)
	}
	return nil
}

// Shutdown stops polling and waits for the current batch to finish. Messages
// not yet published stay in the outbox for the next start.
func (r *Relay) Shutdown(ctx context.Context) error {
	r.once.Do(r.cancel)
	select {
	case <-r.done:
		return nil
	case <-ctx.Done():
		return errors.Join(errors.New("outbox relay did not stop in time"), ctx.Err())
	}
}
