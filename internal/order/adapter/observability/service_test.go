package observability_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	otelcodes "go.opentelemetry.io/otel/codes"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/drew/microservice/internal/order/adapter/observability"
	"github.com/drew/microservice/internal/order/core/domain"
	"github.com/drew/microservice/internal/order/core/port"
)

type stubService struct {
	order   domain.Order
	outcome domain.Outcome
	err     error
}

func (s stubService) CreateOrder(context.Context, port.CreateOrderInput) (domain.Order, error) {
	return s.order, s.err
}
func (s stubService) GetOrder(context.Context, domain.Actor, string) (domain.Order, error) {
	return s.order, s.err
}
func (s stubService) CancelOrder(context.Context, domain.Actor, string) (domain.Order, error) {
	return s.order, s.err
}
func (s stubService) ListOrders(context.Context, domain.Actor, int) ([]domain.Order, error) {
	return []domain.Order{s.order}, s.err
}
func (s stubService) HandleSagaEvent(context.Context, string, domain.SagaEvent) (domain.Order, domain.Outcome, error) {
	return s.order, s.outcome, s.err
}
func (s stubService) CreateCoupon(context.Context, domain.Actor, domain.CouponInput) (domain.Coupon, error) {
	return domain.Coupon{}, s.err
}
func (s stubService) ListCoupons(context.Context, domain.Actor) ([]domain.Coupon, error) {
	return nil, s.err
}

// telemetry gives the decorator real SDK providers backed by in-memory
// exporters, so tests can assert on exactly what would have been exported.
type telemetry struct {
	spans  *tracetest.SpanRecorder
	reader *sdkmetric.ManualReader
}

func newDecorated(t *testing.T, next port.OrderService) (*observability.Service, telemetry) {
	t.Helper()
	tel := telemetry{spans: tracetest.NewSpanRecorder(), reader: sdkmetric.NewManualReader()}
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(tel.spans))
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(tel.reader))
	svc, err := observability.New(next, tp, mp, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	return svc, tel
}

// histogram returns the count and sum of a Float64 histogram.
func (tel telemetry) histogram(t *testing.T, name string) (uint64, float64) {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := tel.reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	var n uint64
	var sum float64
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name == name {
				for _, dp := range m.Data.(metricdata.Histogram[float64]).DataPoints {
					n, sum = n+dp.Count, sum+dp.Sum
				}
			}
		}
	}
	return n, sum
}

// sum returns the value of an Int64 counter, optionally filtered by attribute.
func (tel telemetry) sum(t *testing.T, name string, attrs ...attribute.KeyValue) int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := tel.reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	var total int64
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != name {
				continue
			}
			for _, dp := range m.Data.(metricdata.Sum[int64]).DataPoints {
				match := true
				for _, a := range attrs {
					if v, ok := dp.Attributes.Value(a.Key); !ok || v != a.Value {
						match = false
					}
				}
				if match {
					total += dp.Value
				}
			}
		}
	}
	return total
}

func TestCreateOrder_SuccessIsRecorded(t *testing.T) {
	order := domain.Order{ID: "o1", CustomerID: "c1", Items: []domain.Item{{Quantity: 2, UnitPriceCents: 500}}}
	svc, tel := newDecorated(t, stubService{order: order})

	if _, err := svc.CreateOrder(context.Background(), port.CreateOrderInput{CustomerID: "c1"}); err != nil {
		t.Fatal(err)
	}

	if got := tel.sum(t, "orders.placed"); got != 1 {
		t.Errorf("orders.placed = %d, want 1", got)
	}
	spans := tel.spans.Ended()
	if len(spans) != 1 || spans[0].Name() != "OrderService.CreateOrder" {
		t.Fatalf("spans = %v", spans)
	}
	attrs := attribute.NewSet(spans[0].Attributes()...)
	if v, _ := attrs.Value("order.id"); v.AsString() != "o1" {
		t.Errorf("order.id attribute = %v", v)
	}
	if v, _ := attrs.Value("order.total_cents"); v.AsInt64() != 1000 {
		t.Errorf("order.total_cents attribute = %v", v)
	}
}

func TestCreateOrder_FailureIsClassified(t *testing.T) {
	tests := []struct {
		err        error
		reason     string
		spanStatus otelcodes.Code
	}{
		{fmt.Errorf("%w: x", domain.ErrCouponExhausted), "coupon_exhausted", otelcodes.Unset},
		{domain.ErrInvalidArgument, "invalid_argument", otelcodes.Unset},
		{domain.ErrInventoryUnavailable, "inventory_unavailable", otelcodes.Error},
		{errors.New("db down"), "internal", otelcodes.Error},
	}
	for _, tt := range tests {
		t.Run(tt.reason, func(t *testing.T) {
			svc, tel := newDecorated(t, stubService{err: tt.err})

			_, err := svc.CreateOrder(context.Background(), port.CreateOrderInput{})
			if !errors.Is(err, tt.err) {
				t.Fatalf("decorator changed the error: %v", err)
			}
			if got := tel.sum(t, "orders.rejected", attribute.String("reason", tt.reason)); got != 1 {
				t.Errorf("orders.rejected{reason=%s} = %d", tt.reason, got)
			}
			if got := tel.sum(t, "orders.placed"); got != 0 {
				t.Errorf("orders.placed = %d on failure", got)
			}
			if s := tel.spans.Ended()[0]; s.Status().Code != tt.spanStatus {
				t.Errorf("span status = %v, want %v", s.Status().Code, tt.spanStatus)
			}
		})
	}
}

func TestCancelOrder_CountsOnlySuccess(t *testing.T) {
	cancelled := attribute.String("status", "CANCELLED")
	ok, tel := newDecorated(t, stubService{order: domain.Order{Status: domain.StatusCancelled}})
	_, _ = ok.CancelOrder(context.Background(), domain.Actor{}, "o1")
	if got := tel.sum(t, "orders.transitions", cancelled); got != 1 {
		t.Errorf("orders.transitions{CANCELLED} = %d", got)
	}

	failing, tel := newDecorated(t, stubService{err: domain.ErrInvalidState})
	_, _ = failing.CancelOrder(context.Background(), domain.Actor{}, "o1")
	if got := tel.sum(t, "orders.transitions"); got != 0 {
		t.Errorf("orders.transitions = %d on failure", got)
	}
}

func TestHandleSagaEvent_Metrics(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	confirmed := domain.Order{ID: "o1", Status: domain.StatusConfirmed, CreatedAt: t0, UpdatedAt: t0.Add(2 * time.Second)}

	svc, tel := newDecorated(t, stubService{order: confirmed, outcome: domain.Applied})
	_, _, _ = svc.HandleSagaEvent(context.Background(), "o1", domain.SagaEvent{Kind: domain.PaymentSucceeded})
	if got := tel.sum(t, "orders.transitions", attribute.String("status", "CONFIRMED")); got != 1 {
		t.Errorf("transitions{CONFIRMED} = %d", got)
	}
	if n, sum := tel.histogram(t, "orders.saga.duration"); n != 1 || sum != 2 {
		t.Errorf("saga duration count %d sum %v, want one 2s observation", n, sum)
	}

	stale, tel := newDecorated(t, stubService{order: confirmed, outcome: domain.Stale})
	_, _, _ = stale.HandleSagaEvent(context.Background(), "o1", domain.SagaEvent{Kind: domain.StockReserved})
	if got := tel.sum(t, "orders.transitions"); got != 0 {
		t.Errorf("stale event counted as transition")
	}

	conflict, tel := newDecorated(t, stubService{order: domain.Order{Status: domain.StatusCancelled}, outcome: domain.Conflict})
	_, _, _ = conflict.HandleSagaEvent(context.Background(), "o1", domain.SagaEvent{Kind: domain.Shipped})
	if got := tel.sum(t, "orders.saga.conflicts", attribute.String("event", "shipped")); got != 1 {
		t.Errorf("conflicts = %d", got)
	}
	if s := tel.spans.Ended()[0]; s.Status().Code != otelcodes.Error {
		t.Error("a conflict must mark the span as an error")
	}
}

func TestGetOrder_CreatesSpan(t *testing.T) {
	svc, tel := newDecorated(t, stubService{})
	_, _ = svc.GetOrder(context.Background(), domain.Actor{}, "o1")
	if spans := tel.spans.Ended(); len(spans) != 1 || spans[0].Name() != "OrderService.GetOrder" {
		t.Fatalf("spans = %v", spans)
	}
}
