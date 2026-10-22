// Package eventcodec translates order domain events into the published wire
// format (protobuf, api/proto/events/v1). It is the only order package that
// knows the event schema; repositories use it to fill the outbox.
package eventcodec

import (
	"context"
	"fmt"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/drew/microservice/internal/order/core/domain"
	"github.com/drew/microservice/internal/pkg/events"
	"github.com/drew/microservice/internal/pkg/outbox"
	eventsv1 "github.com/drew/microservice/pkg/pb/events/v1"
)

// Encode builds the outbox message for ev. The current trace context goes in
// the headers, so the publish (moments later, in the relay) and every
// consumer join the trace of the request that caused the event.
func Encode(ctx context.Context, ev domain.Event) (outbox.Message, error) {
	o, at := ev.Order, timestamppb.New(ev.OccurredAt)

	var (
		subject string
		payload proto.Message
	)
	switch ev.Type {
	case domain.EventOrderPlaced:
		a := o.ShippingAddress
		subject = events.OrderPlaced
		payload = &eventsv1.OrderPlaced{
			EventId: ev.ID, OrderId: o.ID, CustomerId: o.CustomerID, Lines: lines(o),
			SubtotalCents: o.SubtotalCents(), DiscountCents: o.Discount.Cents, TotalCents: o.TotalCents(),
			CouponCode: o.Discount.CouponCode, OccurredAt: at,
			ShippingAddress: &eventsv1.Address{
				Name: a.Name, Line1: a.Line1, Line2: a.Line2, City: a.City, PostalCode: a.PostalCode, Country: a.Country,
			},
		}
	case domain.EventOrderConfirmed:
		subject = events.OrderConfirmed
		payload = &eventsv1.OrderConfirmed{
			EventId: ev.ID, OrderId: o.ID, CustomerId: o.CustomerID, TotalCents: o.TotalCents(), OccurredAt: at,
		}
	case domain.EventOrderFailed:
		subject = events.OrderFailed
		payload = &eventsv1.OrderFailed{
			EventId: ev.ID, OrderId: o.ID, CustomerId: o.CustomerID, Reason: o.FailureReason, OccurredAt: at,
		}
	case domain.EventOrderCancelled:
		subject = events.OrderCancelled
		payload = &eventsv1.OrderCancelled{
			EventId: ev.ID, OrderId: o.ID, CustomerId: o.CustomerID, Lines: lines(o),
			PreviousStatus: string(ev.PreviousStatus), OccurredAt: at,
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

func lines(o domain.Order) []*eventsv1.OrderLine {
	out := make([]*eventsv1.OrderLine, len(o.Items))
	for i, it := range o.Items {
		out[i] = &eventsv1.OrderLine{
			ProductId: it.ProductID, Name: it.Name, Quantity: int32(it.Quantity), UnitPriceCents: it.UnitPriceCents,
		}
	}
	return out
}
