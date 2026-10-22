package natsx_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"go.opentelemetry.io/otel"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/drew/microservice/internal/pkg/natsx"
	"github.com/drew/microservice/internal/pkg/natsx/natstest"
	"github.com/drew/microservice/internal/pkg/outbox"
)

var stream = jetstream.StreamConfig{Name: "TEST", Subjects: []string{"test.>"}, Duplicates: time.Minute}

type rig struct {
	js    jetstream.JetStream
	pub   *natsx.Publisher
	tel   natsx.Telemetry
	spans *tracetest.SpanRecorder
}

func newRig(t *testing.T) *rig {
	t.Helper()
	otel.SetTextMapPropagator(propagation.TraceContext{})
	srv := natstest.Start(t)
	spans := tracetest.NewSpanRecorder()
	tel := natsx.Telemetry{
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		TracerProvider: sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans)),
		MeterProvider:  metricnoop.NewMeterProvider(),
	}
	nc, js, err := natsx.Connect(natsx.Config{URL: srv.URL(), Name: t.Name()}, tel.Logger)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	pub, err := natsx.NewPublisher(js, stream, tel)
	if err != nil {
		t.Fatal(err)
	}
	return &rig{js: js, pub: pub, tel: tel, spans: spans}
}

func (r *rig) publish(t *testing.T, ctx context.Context, id string) {
	t.Helper()
	if err := r.pub.Publish(ctx, outbox.Message{ID: id, Subject: "test.event", Payload: []byte("payload-" + id)}); err != nil {
		t.Fatalf("Publish: %v", err)
	}
}

// consume runs a consumer until the test ends.
func (r *rig) consume(t *testing.T, cfg natsx.ConsumerConfig, h natsx.Handler) {
	t.Helper()
	cfg.Stream, cfg.FilterSubjects = stream.Name, []string{"test.>"}
	if cfg.Durable == "" {
		cfg.Durable = "worker"
	}
	if cfg.Backoff == nil {
		cfg.Backoff = []time.Duration{10 * time.Millisecond}
	}
	c, err := natsx.NewConsumer(r.js, cfg, h, r.tel)
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- c.Serve() }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := c.Shutdown(ctx); err != nil {
			t.Errorf("Shutdown: %v", err)
		}
		if err := <-served; err != nil {
			t.Errorf("Serve: %v", err)
		}
	})
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestPublishConsume_ContinuesTrace(t *testing.T) {
	r := newRig(t)
	ctx, parent := r.tel.TracerProvider.Tracer("test").Start(context.Background(), "request")
	r.publish(t, ctx, "e1")
	parent.End()

	got := make(chan natsx.Delivery, 1)
	r.consume(t, natsx.ConsumerConfig{}, func(_ context.Context, d natsx.Delivery) error {
		got <- d
		return nil
	})

	d := <-got
	if d.ID != "e1" || string(d.Data) != "payload-e1" || d.Subject != "test.event" || d.Attempt != 1 {
		t.Fatalf("delivery = %+v", d)
	}
	var kinds []string
	eventually(t, "consumer span", func() bool {
		kinds = kinds[:0]
		for _, s := range r.spans.Ended() {
			if s.SpanContext().TraceID() == parent.SpanContext().TraceID() {
				kinds = append(kinds, s.SpanKind().String())
			}
		}
		return len(kinds) == 3
	})
	t.Logf("spans in trace: %v", kinds) // request (internal), publish (producer), process (consumer)
}

func TestPublish_DeduplicatesByID(t *testing.T) {
	r := newRig(t)
	r.publish(t, context.Background(), "same")
	r.publish(t, context.Background(), "same") // e.g. relay crashed before deleting the outbox row

	s, err := r.js.Stream(context.Background(), stream.Name)
	if err != nil {
		t.Fatal(err)
	}
	info, _ := s.Info(context.Background())
	if info.State.Msgs != 1 {
		t.Fatalf("stream holds %d messages, want 1", info.State.Msgs)
	}
}

func TestConsumer_RetriesUntilSuccess(t *testing.T) {
	r := newRig(t)
	r.publish(t, context.Background(), "e1")
	var calls atomic.Int32
	done := make(chan int, 1)
	r.consume(t, natsx.ConsumerConfig{}, func(_ context.Context, d natsx.Delivery) error {
		if calls.Add(1) < 3 {
			return errors.New("database blip")
		}
		done <- d.Attempt
		return nil
	})
	if attempt := <-done; attempt != 3 {
		t.Fatalf("succeeded on attempt %d, want 3", attempt)
	}
	time.Sleep(100 * time.Millisecond)
	if calls.Load() != 3 {
		t.Fatalf("handler called %d times after ack, want 3", calls.Load())
	}
}

func TestConsumer_PermanentErrorIsNotRetried(t *testing.T) {
	r := newRig(t)
	r.publish(t, context.Background(), "poison")
	var calls atomic.Int32
	r.consume(t, natsx.ConsumerConfig{}, func(context.Context, natsx.Delivery) error {
		calls.Add(1)
		return fmt.Errorf("%w: cannot decode", natsx.ErrPermanent)
	})
	eventually(t, "first delivery", func() bool { return calls.Load() == 1 })
	time.Sleep(200 * time.Millisecond)
	if calls.Load() != 1 {
		t.Fatalf("permanent failure delivered %d times, want 1", calls.Load())
	}
}

func TestConsumer_StopsAfterMaxDeliver(t *testing.T) {
	r := newRig(t)
	r.publish(t, context.Background(), "e1")
	var calls atomic.Int32
	r.consume(t, natsx.ConsumerConfig{MaxDeliver: 3}, func(context.Context, natsx.Delivery) error {
		calls.Add(1)
		return errors.New("always fails")
	})
	eventually(t, "3 attempts", func() bool { return calls.Load() == 3 })
	time.Sleep(200 * time.Millisecond)
	if calls.Load() != 3 {
		t.Fatalf("attempts = %d, want 3 (MaxDeliver)", calls.Load())
	}
}

func TestConsumer_WorkersRunInParallel(t *testing.T) {
	r := newRig(t)
	for i := range 4 {
		r.publish(t, context.Background(), fmt.Sprint("e", i))
	}
	var inFlight, peak atomic.Int32
	var wg sync.WaitGroup
	wg.Add(4)
	release := make(chan struct{})
	r.consume(t, natsx.ConsumerConfig{Workers: 4}, func(context.Context, natsx.Delivery) error {
		n := inFlight.Add(1)
		for p := peak.Load(); n > p && !peak.CompareAndSwap(p, n); p = peak.Load() {
		}
		wg.Done()
		<-release
		inFlight.Add(-1)
		return nil
	})
	wg.Wait() // all four handlers are running at once
	close(release)
	if peak.Load() != 4 {
		t.Fatalf("peak concurrency = %d, want 4", peak.Load())
	}
}

func TestConsumer_SharedDurableSplitsWork(t *testing.T) {
	r := newRig(t)
	const n = 20
	for i := range n {
		r.publish(t, context.Background(), fmt.Sprint("e", i))
	}
	var a, b, total atomic.Int32
	count := func(c *atomic.Int32) natsx.Handler {
		return func(context.Context, natsx.Delivery) error {
			c.Add(1)
			total.Add(1)
			time.Sleep(5 * time.Millisecond)
			return nil
		}
	}
	// Two replicas of the same service: same durable name.
	r.consume(t, natsx.ConsumerConfig{Durable: "svc", Workers: 1}, count(&a))
	r.consume(t, natsx.ConsumerConfig{Durable: "svc", Workers: 1}, count(&b))
	// A different service: its own durable, so it sees every message too.
	var other atomic.Int32
	r.consume(t, natsx.ConsumerConfig{Durable: "other"}, func(context.Context, natsx.Delivery) error {
		other.Add(1)
		return nil
	})

	eventually(t, "all messages", func() bool { return total.Load() == n && other.Load() == n })
	if a.Load() == 0 || b.Load() == 0 {
		t.Errorf("work not shared between replicas: %d / %d", a.Load(), b.Load())
	}
}

func TestConsumer_WaitsForStream(t *testing.T) {
	r := newRig(t)
	got := make(chan string, 1)
	// Consumer starts first, as when inventory boots before order.
	r.consume(t, natsx.ConsumerConfig{}, func(_ context.Context, d natsx.Delivery) error {
		got <- d.ID
		return nil
	})
	time.Sleep(100 * time.Millisecond)
	r.publish(t, context.Background(), "late") // creates the stream
	select {
	case id := <-got:
		if id != "late" {
			t.Fatalf("got %q", id)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("consumer never attached to the stream")
	}
}

func TestShutdown_WaitsForInFlightMessage(t *testing.T) {
	r := newRig(t)
	r.publish(t, context.Background(), "e1")
	started, finished := make(chan struct{}), atomic.Bool{}
	c, err := natsx.NewConsumer(r.js, natsx.ConsumerConfig{Stream: stream.Name, Durable: "w", FilterSubjects: []string{"test.>"}},
		func(ctx context.Context, _ natsx.Delivery) error {
			close(started)
			time.Sleep(200 * time.Millisecond)
			finished.Store(ctx.Err() == nil) // not cancelled by Shutdown
			return nil
		}, r.tel)
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = c.Serve() }()
	<-started
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if !finished.Load() {
		t.Fatal("Shutdown returned before the in-flight handler finished cleanly")
	}
}
