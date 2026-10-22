// Package courier is a driving adapter with no network at all: a timer.
// Every tick it asks the core to move due parcels along, simulating the
// carrier. It runs as a lifecycle.Server like the HTTP and gRPC servers.
package courier

import (
	"context"
	"log/slog"
	"time"

	"go.opentelemetry.io/otel/metric"

	"github.com/drew/microservice/internal/pkg/worker"
	"github.com/drew/microservice/internal/shipping/core/port"
)

// batch matches the service's claim size: a full batch means more are due.
const batch = 50

// New ticks every interval. Metric: shipments.courier.moved.
func New(svc port.ShippingService, interval time.Duration, logger *slog.Logger, mp metric.MeterProvider) (*worker.Periodic, error) {
	moved, err := mp.Meter("github.com/drew/microservice/internal/shipping/adapter/courier").Int64Counter(
		"shipments.courier.moved", metric.WithDescription("Parcels the courier moved a step."), metric.WithUnit("{parcel}"))
	if err != nil {
		return nil, err
	}
	return worker.New("courier", interval, logger, func(ctx context.Context) (bool, error) {
		n, err := svc.AdvanceDue(ctx)
		moved.Add(ctx, int64(n))
		return n >= batch, err
	}), nil
}
