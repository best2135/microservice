// Package observability provides a decorator that adds business-level
// tracing, metrics and logs around the OrderService port.
//
// Because the decorator implements the same interface it wraps, the core
// stays free of OpenTelemetry imports and the adapters don't know (or care)
// whether they're talking to the plain or the instrumented service.
package observability

import (
	"context"
	"errors"
	"log/slog"
	"strings"

	"go.opentelemetry.io/otel/attribute"
	otelcodes "go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/drew/microservice/internal/order/core/domain"
	"github.com/drew/microservice/internal/order/core/port"
)

const instrumentationName = "github.com/drew/microservice/internal/order"

// Service decorates a port.OrderService.
type Service struct {
	next   port.OrderService
	tracer trace.Tracer
	logger *slog.Logger

	placed      metric.Int64Counter
	rejected    metric.Int64Counter
	value       metric.Int64Histogram
	transitions metric.Int64Counter
	sagaTime    metric.Float64Histogram
	conflicts   metric.Int64Counter
}

var _ port.OrderService = (*Service)(nil)

// New wraps next with spans, metrics and structured logs.
//
//	orders.placed                   orders accepted (they start PENDING)
//	orders.rejected{reason}         placements refused synchronously
//	orders.value                    total of placed orders, cents
//	orders.transitions{status,reason} status changes, from saga events and cancels
//	orders.saga.duration{outcome}   placed → CONFIRMED or FAILED, seconds
//	orders.saga.conflicts{event}    events contradicting the order (see domain.Conflict)
func New(next port.OrderService, tp trace.TracerProvider, mp metric.MeterProvider, logger *slog.Logger) (*Service, error) {
	meter := mp.Meter(instrumentationName)
	s := &Service{next: next, tracer: tp.Tracer(instrumentationName), logger: logger}

	var err error
	if s.placed, err = meter.Int64Counter("orders.placed",
		metric.WithDescription("Orders accepted; they start PENDING."), metric.WithUnit("{order}")); err != nil {
		return nil, err
	}
	if s.rejected, err = meter.Int64Counter("orders.rejected",
		metric.WithDescription("Placements refused synchronously, by reason."), metric.WithUnit("{order}")); err != nil {
		return nil, err
	}
	if s.value, err = meter.Int64Histogram("orders.value",
		metric.WithDescription("Order total value in cents."), metric.WithUnit("{cent}"),
		metric.WithExplicitBucketBoundaries(1000, 5000, 10000, 25000, 50000, 100000, 250000, 500000)); err != nil {
		return nil, err
	}
	if s.transitions, err = meter.Int64Counter("orders.transitions",
		metric.WithDescription("Order status changes, by new status."), metric.WithUnit("{transition}")); err != nil {
		return nil, err
	}
	if s.sagaTime, err = meter.Float64Histogram("orders.saga.duration",
		metric.WithDescription("Time from placing an order to CONFIRMED or FAILED."), metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 300)); err != nil {
		return nil, err
	}
	if s.conflicts, err = meter.Int64Counter("orders.saga.conflicts",
		metric.WithDescription("Saga events that contradict the order's state."), metric.WithUnit("{event}")); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Service) CreateOrder(ctx context.Context, in port.CreateOrderInput) (domain.Order, error) {
	ctx, span := s.tracer.Start(ctx, "OrderService.CreateOrder", trace.WithAttributes(
		attribute.String("customer.id", in.CustomerID),
		attribute.Int("order.line_count", len(in.Lines)),
	))
	defer span.End()

	o, err := s.next.CreateOrder(ctx, in)
	if err != nil {
		reason := Reason(err)
		s.rejected.Add(ctx, 1, metric.WithAttributes(attribute.String("reason", reason)))
		recordError(span, err, reason)
		s.logger.WarnContext(ctx, "order rejected",
			slog.String("customer_id", in.CustomerID), slog.String("reason", reason), slog.Any("error", err))
		return o, err
	}

	s.placed.Add(ctx, 1)
	s.value.Record(ctx, o.TotalCents())
	span.SetAttributes(attribute.String("order.id", o.ID), attribute.Int64("order.total_cents", o.TotalCents()),
		attribute.String("order.coupon", o.Discount.CouponCode))
	s.logger.InfoContext(ctx, "order placed",
		slog.String("order_id", o.ID), slog.String("customer_id", o.CustomerID),
		slog.Int64("total_cents", o.TotalCents()), slog.String("coupon", o.Discount.CouponCode))
	return o, nil
}

func (s *Service) GetOrder(ctx context.Context, actor domain.Actor, id string) (domain.Order, error) {
	ctx, span := s.tracer.Start(ctx, "OrderService.GetOrder", trace.WithAttributes(attribute.String("order.id", id)))
	defer span.End()

	o, err := s.next.GetOrder(ctx, actor, id)
	if err != nil {
		recordError(span, err, Reason(err))
	}
	return o, err
}

func (s *Service) ListOrders(ctx context.Context, actor domain.Actor, limit int) ([]domain.Order, error) {
	ctx, span := s.tracer.Start(ctx, "OrderService.ListOrders")
	defer span.End()

	orders, err := s.next.ListOrders(ctx, actor, limit)
	if err != nil {
		recordError(span, err, Reason(err))
	}
	span.SetAttributes(attribute.Int("order.count", len(orders)))
	return orders, err
}

func (s *Service) CancelOrder(ctx context.Context, actor domain.Actor, id string) (domain.Order, error) {
	ctx, span := s.tracer.Start(ctx, "OrderService.CancelOrder", trace.WithAttributes(attribute.String("order.id", id)))
	defer span.End()

	o, err := s.next.CancelOrder(ctx, actor, id)
	if err != nil {
		recordError(span, err, Reason(err))
		return o, err
	}
	s.transitions.Add(ctx, 1, metric.WithAttributes(attribute.String("status", string(o.Status))))
	s.logger.InfoContext(ctx, "order cancelled", slog.String("order_id", id))
	return o, nil
}

func (s *Service) HandleSagaEvent(ctx context.Context, orderID string, e domain.SagaEvent) (domain.Order, domain.Outcome, error) {
	ctx, span := s.tracer.Start(ctx, "OrderService.HandleSagaEvent", trace.WithAttributes(
		attribute.String("order.id", orderID), attribute.String("saga.event", string(e.Kind)),
	))
	defer span.End()

	o, outcome, err := s.next.HandleSagaEvent(ctx, orderID, e)
	if err != nil {
		recordError(span, err, Reason(err))
		return o, outcome, err
	}
	span.SetAttributes(attribute.String("saga.outcome", string(outcome)), attribute.String("order.status", string(o.Status)))
	switch outcome {
	case domain.Applied:
		// reason is empty except for FAILED, so the label stays tiny.
		s.transitions.Add(ctx, 1, metric.WithAttributes(attribute.String("status", string(o.Status)), attribute.String("reason", o.FailureReason)))
		if o.Status == domain.StatusConfirmed || o.Status == domain.StatusFailed {
			s.sagaTime.Record(ctx, o.UpdatedAt.Sub(o.CreatedAt).Seconds(),
				metric.WithAttributes(attribute.String("outcome", strings.ToLower(string(o.Status)))))
		}
		s.logger.InfoContext(ctx, "order status changed", slog.String("order_id", orderID),
			slog.String("event", string(e.Kind)), slog.String("status", string(o.Status)), slog.String("reason", o.FailureReason))
	case domain.Conflict:
		s.conflicts.Add(ctx, 1, metric.WithAttributes(attribute.String("event", string(e.Kind))))
		span.SetStatus(otelcodes.Error, "saga event contradicts order state")
		s.logger.ErrorContext(ctx, "saga event contradicts order state: needs a human",
			slog.String("order_id", orderID), slog.String("event", string(e.Kind)), slog.String("status", string(o.Status)))
	}
	return o, outcome, nil
}

func (s *Service) CreateCoupon(ctx context.Context, actor domain.Actor, in domain.CouponInput) (domain.Coupon, error) {
	ctx, span := s.tracer.Start(ctx, "OrderService.CreateCoupon")
	defer span.End()
	c, err := s.next.CreateCoupon(ctx, actor, in)
	if err != nil {
		recordError(span, err, Reason(err))
	}
	return c, err
}

func (s *Service) ListCoupons(ctx context.Context, actor domain.Actor) ([]domain.Coupon, error) {
	ctx, span := s.tracer.Start(ctx, "OrderService.ListCoupons")
	defer span.End()
	cs, err := s.next.ListCoupons(ctx, actor)
	if err != nil {
		recordError(span, err, Reason(err))
	}
	return cs, err
}

// Reason classifies an error into a small, fixed set of values that are safe
// to use as a metric label (unbounded labels explode time-series storage).
func Reason(err error) string {
	switch {
	case errors.Is(err, domain.ErrInvalidArgument):
		return "invalid_argument"
	case errors.Is(err, domain.ErrNotFound):
		return "not_found"
	case errors.Is(err, domain.ErrInvalidState):
		return "invalid_state"
	case errors.Is(err, domain.ErrForbidden):
		return "forbidden"
	case errors.Is(err, domain.ErrProductNotFound):
		return "product_not_found"
	case errors.Is(err, domain.ErrCouponInvalid):
		return "coupon_invalid"
	case errors.Is(err, domain.ErrCouponExhausted):
		return "coupon_exhausted"
	case errors.Is(err, domain.ErrCouponExists):
		return "coupon_exists"
	case errors.Is(err, domain.ErrNoShippingAddress):
		return "no_shipping_address"
	case errors.Is(err, domain.ErrInventoryUnavailable):
		return "inventory_unavailable"
	case errors.Is(err, domain.ErrCustomerUnavailable):
		return "customer_unavailable"
	case errors.Is(err, domain.ErrConflict):
		return "conflict"
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return "cancelled"
	default:
		return "internal"
	}
}

// recordError marks the span failed only for server-side faults; client
// mistakes (bad input, unknown order) are expected and shouldn't page anyone.
func recordError(span trace.Span, err error, reason string) {
	span.SetAttributes(attribute.String("error.reason", reason))
	span.RecordError(err)
	switch reason {
	case "internal", "inventory_unavailable", "customer_unavailable", "conflict":
		span.SetStatus(otelcodes.Error, err.Error())
	}
}
