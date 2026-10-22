package natsx

import (
	"context"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	otelcodes "go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
	"go.opentelemetry.io/otel/trace"

	"github.com/drew/microservice/internal/pkg/outbox"
)

const instrumentationName = "github.com/drew/microservice/internal/pkg/natsx"

// Publisher publishes outbox messages to a JetStream stream. It implements
// outbox.Publisher.
type Publisher struct {
	js     jetstream.JetStream
	stream jetstream.StreamConfig
	tracer trace.Tracer
	sent   metric.Int64Counter

	streamReady atomic.Bool
}

var (
	_ outbox.Publisher = (*Publisher)(nil)
	_ outbox.Preparer  = (*Publisher)(nil)
)

// NewPublisher publishes into the stream described by stream, creating or
// updating it before the first publish. The producer owns its stream.
func NewPublisher(js jetstream.JetStream, stream jetstream.StreamConfig, tel Telemetry) (*Publisher, error) {
	sent, err := tel.MeterProvider.Meter(instrumentationName).Int64Counter("messaging.client.sent.messages",
		metric.WithDescription("Messages published to NATS."), metric.WithUnit("{message}"))
	if err != nil {
		return nil, err
	}
	return &Publisher{js: js, stream: stream, tracer: tel.TracerProvider.Tracer(instrumentationName), sent: sent}, nil
}

// Publish sends msg and waits for JetStream to store it. The message ID goes
// in the Nats-Msg-Id header, so JetStream discards a re-publish of the same
// event within the stream's duplicate window.
func (p *Publisher) Publish(ctx context.Context, msg outbox.Message) error {
	ctx, span := p.tracer.Start(ctx, "publish "+msg.Subject, trace.WithSpanKind(trace.SpanKindProducer),
		trace.WithAttributes(
			semconv.MessagingSystemKey.String("nats"),
			semconv.MessagingDestinationName(msg.Subject),
			semconv.MessagingMessageID(msg.ID),
			semconv.MessagingOperationTypeSend,
		))
	defer span.End()

	err := p.publish(ctx, msg)
	outcome := "ok"
	if err != nil {
		outcome = "error"
		span.RecordError(err)
		span.SetStatus(otelcodes.Error, err.Error())
	}
	p.sent.Add(ctx, 1, metric.WithAttributes(
		attribute.String("messaging.destination.name", msg.Subject), attribute.String("outcome", outcome)))
	return err
}

// Prepare creates or updates the stream, so consumers can attach before the
// first event is published.
func (p *Publisher) Prepare(ctx context.Context) error {
	if p.streamReady.Load() {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if _, err := p.js.CreateOrUpdateStream(ctx, p.stream); err != nil {
		return fmt.Errorf("nats: ensure stream %s: %w", p.stream.Name, err)
	}
	p.streamReady.Store(true)
	return nil
}

func (p *Publisher) publish(ctx context.Context, msg outbox.Message) error {
	if err := p.Prepare(ctx); err != nil {
		return err
	}

	header := nats.Header{}
	for k, v := range msg.Headers {
		header.Set(k, v)
	}
	// Overwrite the stored traceparent with this publish span, so consumers
	// become children of it.
	otel.GetTextMapPropagator().Inject(ctx, headerCarrier(header))

	if _, err := p.js.PublishMsg(ctx, &nats.Msg{Subject: msg.Subject, Data: msg.Payload, Header: header},
		jetstream.WithMsgID(msg.ID)); err != nil {
		return fmt.Errorf("nats: publish %s: %w", msg.Subject, err)
	}
	return nil
}
