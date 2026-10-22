// Package eventcodec translates payment domain events into the published
// wire format (protobuf, stream PAYMENTS).
package eventcodec

import (
	"context"
	"fmt"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/drew/microservice/internal/payment/core/domain"
	"github.com/drew/microservice/internal/pkg/events"
	"github.com/drew/microservice/internal/pkg/outbox"
	eventsv1 "github.com/drew/microservice/pkg/pb/events/v1"
)

// EncodeAll builds outbox messages for evs, carrying the current trace.
func EncodeAll(ctx context.Context, evs []domain.Event) ([]outbox.Message, error) {
	out := make([]outbox.Message, 0, len(evs))
	for _, ev := range evs {
		p, at := ev.Payment, timestamppb.New(ev.OccurredAt)
		var (
			subject string
			payload proto.Message
		)
		switch ev.Type {
		case domain.EventSucceeded:
			subject, payload = events.PaymentSucceeded, &eventsv1.PaymentSucceeded{
				EventId: ev.ID, OrderId: p.OrderID, CustomerId: p.CustomerID, AmountCents: p.AmountCents, PaymentId: p.ProviderRef, OccurredAt: at,
			}
		case domain.EventFailed:
			subject, payload = events.PaymentFailed, &eventsv1.PaymentFailed{
				EventId: ev.ID, OrderId: p.OrderID, CustomerId: p.CustomerID, Reason: p.FailureReason, OccurredAt: at,
			}
		case domain.EventRefunded:
			subject, payload = events.PaymentRefunded, &eventsv1.PaymentRefunded{
				EventId: ev.ID, OrderId: p.OrderID, CustomerId: p.CustomerID, AmountCents: p.AmountCents, OccurredAt: at,
			}
		default:
			return nil, fmt.Errorf("eventcodec: unknown event type %q", ev.Type)
		}
		data, err := proto.Marshal(payload)
		if err != nil {
			return nil, fmt.Errorf("eventcodec: encode %s: %w", ev.ID, err)
		}
		headers := map[string]string{}
		otel.GetTextMapPropagator().Inject(ctx, propagation.MapCarrier(headers))
		out = append(out, outbox.Message{ID: ev.ID, Subject: subject, Payload: data, Headers: headers, CreatedAt: ev.OccurredAt})
	}
	return out, nil
}
