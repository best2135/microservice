// Package eventcodec translates inventory domain events into the published
// wire format (protobuf, stream INVENTORY).
package eventcodec

import (
	"context"
	"fmt"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/drew/microservice/internal/inventory/core/domain"
	"github.com/drew/microservice/internal/pkg/events"
	"github.com/drew/microservice/internal/pkg/outbox"
	eventsv1 "github.com/drew/microservice/pkg/pb/events/v1"
)

// Encode builds the outbox message for ev, carrying the current trace.
func Encode(ctx context.Context, ev domain.Event) (outbox.Message, error) {
	at := timestamppb.New(ev.OccurredAt)
	var (
		subject string
		payload proto.Message
	)
	switch ev.Type {
	case domain.EventStockReserved:
		subject, payload = events.StockReserved, &eventsv1.StockReserved{EventId: ev.ID, OrderId: ev.OrderID, OccurredAt: at}
	case domain.EventStockRejected:
		subject, payload = events.StockRejected, &eventsv1.StockRejected{
			EventId: ev.ID, OrderId: ev.OrderID, Reason: ev.Reason, ProductId: ev.ProductID, OccurredAt: at,
		}
	case domain.EventLowStock:
		subject, payload = events.LowStock, &eventsv1.LowStock{
			EventId: ev.ID, ProductId: ev.Product.ID, Name: ev.Product.Name,
			Stock: int32(ev.Product.Stock), Threshold: int32(ev.Product.LowStockThreshold), OccurredAt: at,
		}
	default:
		return outbox.Message{}, fmt.Errorf("eventcodec: unknown event type %q", ev.Type)
	}
	data, err := proto.Marshal(payload)
	if err != nil {
		return outbox.Message{}, fmt.Errorf("eventcodec: encode %s: %w", ev.ID, err)
	}
	headers := map[string]string{}
	otel.GetTextMapPropagator().Inject(ctx, propagation.MapCarrier(headers))
	return outbox.Message{ID: ev.ID, Subject: subject, Payload: data, Headers: headers, CreatedAt: ev.OccurredAt}, nil
}

// EncodeAll encodes several events.
func EncodeAll(ctx context.Context, evs []domain.Event) ([]outbox.Message, error) {
	out := make([]outbox.Message, 0, len(evs))
	for _, ev := range evs {
		m, err := Encode(ctx, ev)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, nil
}
