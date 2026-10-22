// Package eventcodec translates cart domain events into the published wire
// format (protobuf, stream CARTS).
package eventcodec

import (
	"context"
	"fmt"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/drew/microservice/internal/cart/core/domain"
	"github.com/drew/microservice/internal/pkg/events"
	"github.com/drew/microservice/internal/pkg/outbox"
	eventsv1 "github.com/drew/microservice/pkg/pb/events/v1"
)

// Encode builds the outbox message for ev, carrying the current trace.
func Encode(ctx context.Context, ev domain.Event) (outbox.Message, error) {
	if ev.Type != domain.EventExpired {
		return outbox.Message{}, fmt.Errorf("eventcodec: unknown event type %q", ev.Type)
	}
	data, err := proto.Marshal(&eventsv1.CartExpired{
		EventId: ev.ID, CustomerId: ev.Cart.CustomerID, ItemCount: int32(len(ev.Cart.Items)),
		OccurredAt: timestamppb.New(ev.OccurredAt),
	})
	if err != nil {
		return outbox.Message{}, fmt.Errorf("eventcodec: encode %s: %w", ev.ID, err)
	}
	headers := map[string]string{}
	otel.GetTextMapPropagator().Inject(ctx, propagation.MapCarrier(headers))
	return outbox.Message{ID: ev.ID, Subject: events.CartExpired, Payload: data, Headers: headers, CreatedAt: ev.OccurredAt}, nil
}
