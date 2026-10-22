package provider

import (
	"context"
	"errors"
	"time"

	"go.opentelemetry.io/otel/attribute"
	otelcodes "go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/drew/microservice/internal/payment/core/domain"
	"github.com/drew/microservice/internal/payment/core/port"
)

// Instrumented decorates any PaymentProvider with a client span per call and
// two metrics: payments.provider.calls{op, outcome} and
// payments.provider.duration{op}. The decorator pattern works on the driven
// side just as on the driving side: the core can't tell it's there.
type Instrumented struct {
	next     port.PaymentProvider
	tracer   trace.Tracer
	calls    metric.Int64Counter
	duration metric.Float64Histogram
}

var _ port.PaymentProvider = (*Instrumented)(nil)

// Instrument wraps next.
func Instrument(next port.PaymentProvider, tp trace.TracerProvider, mp metric.MeterProvider) (*Instrumented, error) {
	meter := mp.Meter("github.com/drew/microservice/internal/payment/adapter/provider")
	calls, err := meter.Int64Counter("payments.provider.calls",
		metric.WithDescription("Calls to the payment provider, by operation and outcome."), metric.WithUnit("{call}"))
	if err != nil {
		return nil, err
	}
	duration, err := meter.Float64Histogram("payments.provider.duration",
		metric.WithDescription("Payment provider call latency."), metric.WithUnit("s"))
	if err != nil {
		return nil, err
	}
	return &Instrumented{next: next, tracer: tp.Tracer("payment-provider"), calls: calls, duration: duration}, nil
}

func (i *Instrumented) Charge(ctx context.Context, key, customerID string, amountCents int64) (string, error) {
	var ref string
	err := i.observe(ctx, "charge", key, func(ctx context.Context) (err error) {
		ref, err = i.next.Charge(ctx, key, customerID, amountCents)
		return err
	})
	return ref, err
}

func (i *Instrumented) Refund(ctx context.Context, key, ref string, amountCents int64) error {
	return i.observe(ctx, "refund", key, func(ctx context.Context) error {
		return i.next.Refund(ctx, key, ref, amountCents)
	})
}

func (i *Instrumented) observe(ctx context.Context, op, key string, fn func(context.Context) error) error {
	ctx, span := i.tracer.Start(ctx, "payment_provider."+op, trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(attribute.String("order.id", key)))
	defer span.End()
	start := time.Now()
	err := fn(ctx)

	outcome := "ok"
	switch {
	case errors.Is(err, domain.ErrDeclined):
		outcome = "declined" // a business outcome, not a fault
	case err != nil:
		outcome = "error"
		span.RecordError(err)
		span.SetStatus(otelcodes.Error, err.Error())
	}
	span.SetAttributes(attribute.String("outcome", outcome))
	attrs := metric.WithAttributes(attribute.String("op", op), attribute.String("outcome", outcome))
	i.calls.Add(ctx, 1, attrs)
	i.duration.Record(ctx, time.Since(start).Seconds(), metric.WithAttributes(attribute.String("op", op)))
	return err
}
