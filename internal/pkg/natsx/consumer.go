package natsx

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	otelcodes "go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
	"go.opentelemetry.io/otel/trace"
)

// Delivery is one message handed to a Handler.
type Delivery struct {
	Subject string
	Data    []byte
	// ID is the publisher's Nats-Msg-Id: the event ID, usable as an
	// idempotency key.
	ID string
	// Attempt is 1 on first delivery and increases with each redelivery.
	Attempt int
}

// Handler processes one delivery. Returning nil acknowledges it; an error
// wrapping ErrPermanent terminates it; any other error schedules a retry.
// Handlers run concurrently and must be idempotent: delivery is
// at-least-once.
type Handler func(ctx context.Context, d Delivery) error

// ConsumerConfig describes a durable pull consumer and its worker pool.
type ConsumerConfig struct {
	Stream string
	// Durable names the consumer. Every replica of a service uses the same
	// name, so they share the work (each message goes to one of them),
	// while different services each get their own copy of every message.
	Durable        string
	FilterSubjects []string
	// Workers is how many messages are processed concurrently. Default 4.
	Workers int
	// MaxDeliver caps attempts per message, after which it is dropped and
	// logged at error level (a dead letter). Default 10.
	MaxDeliver int
	// AckWait is how long a worker may hold a message before JetStream
	// assumes it died and redelivers. Default 30s.
	AckWait time.Duration
	// Backoff is the redelivery delay after a failed attempt n (index n-1,
	// last value repeats). Default 1s, 2s, 5s, 10s, 30s.
	Backoff []time.Duration
}

// Consumer runs a worker pool over a JetStream durable consumer. It
// implements lifecycle.Server.
type Consumer struct {
	js      jetstream.JetStream
	cfg     ConsumerConfig
	handler Handler
	logger  *slog.Logger
	tracer  trace.Tracer

	processed metric.Float64Histogram
	meter     metric.Meter

	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
	mu     sync.Mutex
	iter   jetstream.MessagesContext
}

// NewConsumer validates cfg; Serve does the network work.
func NewConsumer(js jetstream.JetStream, cfg ConsumerConfig, handler Handler, tel Telemetry) (*Consumer, error) {
	if cfg.Stream == "" || cfg.Durable == "" || len(cfg.FilterSubjects) == 0 {
		return nil, errors.New("natsx: consumer needs Stream, Durable and FilterSubjects")
	}
	if cfg.Workers <= 0 {
		cfg.Workers = 4
	}
	if cfg.MaxDeliver <= 0 {
		cfg.MaxDeliver = 10
	}
	if cfg.AckWait <= 0 {
		cfg.AckWait = 30 * time.Second
	}
	if len(cfg.Backoff) == 0 {
		cfg.Backoff = []time.Duration{time.Second, 2 * time.Second, 5 * time.Second, 10 * time.Second, 30 * time.Second}
	}
	processed, err := tel.MeterProvider.Meter(instrumentationName).Float64Histogram("messaging.process.duration",
		metric.WithDescription("Time spent handling a message, by outcome."), metric.WithUnit("s"))
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Consumer{
		js: js, cfg: cfg, handler: handler, logger: tel.Logger.With(slog.String("consumer", cfg.Durable)),
		tracer: tel.TracerProvider.Tracer(instrumentationName), processed: processed,
		meter: tel.MeterProvider.Meter(instrumentationName),
		ctx:   ctx, cancel: cancel, done: make(chan struct{}),
	}, nil
}

func (c *Consumer) Name() string { return "consumer " + c.cfg.Durable }

// Serve attaches to the durable consumer (retrying until the stream exists
// and NATS is reachable), then feeds messages to the workers until Shutdown.
func (c *Consumer) Serve() error {
	defer close(c.done)

	cons, err := c.attach()
	if err != nil {
		return nil // shut down while waiting
	}
	if reg, err := c.observeBacklog(cons); err != nil {
		c.logger.Warn("consumer: backlog metric unavailable", slog.Any("error", err))
	} else {
		defer reg.Unregister()
	}
	// Buffer only what the workers can start soon; the rest stays in the
	// stream where another replica can take it.
	iter, err := cons.Messages(jetstream.PullMaxMessages(c.cfg.Workers * 2))
	if err != nil {
		return fmt.Errorf("natsx: consume %s: %w", c.cfg.Durable, err)
	}
	c.mu.Lock()
	c.iter = iter
	c.mu.Unlock()
	if c.ctx.Err() != nil {
		iter.Stop()
	}

	jobs := make(chan jetstream.Msg)
	var workers sync.WaitGroup
	for range c.cfg.Workers {
		workers.Go(func() {
			for msg := range jobs {
				c.handle(msg)
			}
		})
	}
	defer workers.Wait()
	defer close(jobs)

	c.logger.Info("consumer started", slog.Any("subjects", c.cfg.FilterSubjects), slog.Int("workers", c.cfg.Workers))
	for {
		msg, err := iter.Next()
		if errors.Is(err, jetstream.ErrMsgIteratorClosed) {
			return nil // Shutdown called Stop
		}
		if err != nil {
			// Heartbeat misses during a NATS outage land here; the iterator
			// keeps trying in the background.
			c.logger.Debug("consumer: next message", slog.Any("error", err))
			continue
		}
		jobs <- msg
	}
}

func (c *Consumer) attach() (jetstream.Consumer, error) {
	cfg := jetstream.ConsumerConfig{
		Durable:        c.cfg.Durable,
		FilterSubjects: c.cfg.FilterSubjects,
		AckPolicy:      jetstream.AckExplicitPolicy,
		DeliverPolicy:  jetstream.DeliverAllPolicy,
		AckWait:        c.cfg.AckWait,
		MaxDeliver:     c.cfg.MaxDeliver,
		MaxAckPending:  c.cfg.Workers * 4,
	}
	for attempt, wait := 0, 500*time.Millisecond; ; attempt, wait = attempt+1, min(wait*2, 5*time.Second) {
		ctx, cancel := context.WithTimeout(c.ctx, 5*time.Second)
		cons, err := c.js.CreateOrUpdateConsumer(ctx, c.cfg.Stream, cfg)
		cancel()
		if err == nil {
			return cons, nil
		}
		// Normal at first start: the producer creates the stream. Say so
		// once, then keep quiet unless it drags on.
		level := slog.LevelDebug
		if attempt == 0 || attempt%10 == 9 {
			level = slog.LevelInfo
		}
		c.logger.Log(c.ctx, level, "consumer: waiting for stream", slog.String("stream", c.cfg.Stream), slog.Any("error", err))
		select {
		case <-c.ctx.Done():
			return nil, c.ctx.Err()
		case <-time.After(wait):
		}
	}
}

// observeBacklog exports messaging.consumer.backlog: messages in the stream
// this consumer hasn't received yet (state=pending) and received but not yet
// acknowledged (state=unacked). A growing backlog means the workers can't
// keep up, or the service is down.
func (c *Consumer) observeBacklog(cons jetstream.Consumer) (metric.Registration, error) {
	gauge, err := c.meter.Int64ObservableGauge("messaging.consumer.backlog",
		metric.WithDescription("Messages waiting for this consumer."), metric.WithUnit("{message}"))
	if err != nil {
		return nil, err
	}
	group := attribute.String("messaging.consumer.group.name", c.cfg.Durable)
	return c.meter.RegisterCallback(func(ctx context.Context, o metric.Observer) error {
		ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		info, err := cons.Info(ctx)
		if err != nil {
			return nil // NATS unreachable: skip this observation
		}
		o.ObserveInt64(gauge, int64(info.NumPending), metric.WithAttributes(group, attribute.String("state", "pending")))
		o.ObserveInt64(gauge, int64(info.NumAckPending), metric.WithAttributes(group, attribute.String("state", "unacked")))
		return nil
	}, gauge)
}

func (c *Consumer) handle(msg jetstream.Msg) {
	start := time.Now()
	attempt := 1
	if md, err := msg.Metadata(); err == nil {
		attempt = int(md.NumDelivered)
	}
	d := Delivery{Subject: msg.Subject(), Data: msg.Data(), ID: msg.Headers().Get(nats.MsgIdHdr), Attempt: attempt}

	// Not derived from c.ctx: Shutdown lets in-flight messages finish. The
	// timeout matches AckWait, after which JetStream redelivers anyway.
	ctx, cancel := context.WithTimeout(context.Background(), c.cfg.AckWait)
	defer cancel()
	// Continue the producer's trace.
	ctx = otel.GetTextMapPropagator().Extract(ctx, headerCarrier(msg.Headers()))
	ctx, span := c.tracer.Start(ctx, "process "+d.Subject, trace.WithSpanKind(trace.SpanKindConsumer),
		trace.WithAttributes(
			semconv.MessagingSystemKey.String("nats"),
			semconv.MessagingDestinationName(d.Subject),
			semconv.MessagingConsumerGroupName(c.cfg.Durable),
			semconv.MessagingMessageID(d.ID),
			semconv.MessagingOperationTypeProcess,
			attribute.Int("messaging.delivery.attempt", attempt),
		))
	defer span.End()
	logger := c.logger.With(slog.String("subject", d.Subject), slog.String("message_id", d.ID), slog.Int("attempt", attempt))

	err := c.handler(ctx, d)
	var outcome string
	switch {
	case err == nil:
		outcome = "ack"
		c.settle(ctx, logger, msg.Ack())
	case errors.Is(err, ErrPermanent):
		outcome = "term"
		span.SetStatus(otelcodes.Error, err.Error())
		logger.ErrorContext(ctx, "message rejected permanently, dropping", slog.Any("error", err))
		c.settle(ctx, logger, msg.Term())
	case attempt >= c.cfg.MaxDeliver:
		outcome = "dead_letter"
		span.SetStatus(otelcodes.Error, err.Error())
		logger.ErrorContext(ctx, "message failed on its last attempt, dropping", slog.Any("error", err))
		c.settle(ctx, logger, msg.Term())
	default:
		outcome = "retry"
		delay := c.cfg.Backoff[min(attempt, len(c.cfg.Backoff))-1]
		logger.WarnContext(ctx, "message failed, will retry", slog.Duration("retry_in", delay), slog.Any("error", err))
		c.settle(ctx, logger, msg.NakWithDelay(delay))
	}
	if err != nil {
		span.RecordError(err)
	}
	span.SetAttributes(attribute.String("messaging.outcome", outcome))
	c.processed.Record(ctx, time.Since(start).Seconds(), metric.WithAttributes(
		attribute.String("messaging.destination.name", d.Subject),
		attribute.String("messaging.consumer.group.name", c.cfg.Durable),
		attribute.String("outcome", outcome)))
}

// settle logs a failed ack/nak/term. If an ack is lost the message comes back
// after AckWait, which idempotent handlers tolerate.
func (c *Consumer) settle(ctx context.Context, logger *slog.Logger, err error) {
	if err != nil {
		logger.WarnContext(ctx, "consumer: could not settle message", slog.Any("error", err))
	}
}

// Shutdown stops fetching and waits for in-flight messages to finish.
// Messages buffered but not started are redelivered later (to this or
// another replica).
func (c *Consumer) Shutdown(ctx context.Context) error {
	c.cancel()
	c.mu.Lock()
	if c.iter != nil {
		c.iter.Stop()
	}
	c.mu.Unlock()
	select {
	case <-c.done:
		return nil
	case <-ctx.Done():
		return errors.Join(fmt.Errorf("consumer %s did not stop in time", c.cfg.Durable), ctx.Err())
	}
}
