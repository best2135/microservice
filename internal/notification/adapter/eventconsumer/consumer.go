// Package eventconsumer is the notification service's main driving adapter:
// events from every stream become HandleEvent calls.
package eventconsumer

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"google.golang.org/protobuf/proto"

	"github.com/drew/microservice/internal/notification/core/domain"
	"github.com/drew/microservice/internal/notification/core/port"
	"github.com/drew/microservice/internal/pkg/events"
	"github.com/drew/microservice/internal/pkg/natsx"
	eventsv1 "github.com/drew/microservice/pkg/pb/events/v1"
)

// Durable is the consumer name shared by every notification replica.
const Durable = "notification"

// Configs: one consumer per stream, each with only the subjects worth a message.
func Configs() []natsx.ConsumerConfig {
	c := func(stream string, subjects ...string) natsx.ConsumerConfig {
		// Sending is I/O bound: more workers, more throughput.
		return natsx.ConsumerConfig{Stream: stream, Durable: Durable, FilterSubjects: subjects, Workers: 8}
	}
	return []natsx.ConsumerConfig{
		c(events.StreamOrders, events.OrderConfirmed, events.OrderFailed, events.OrderCancelled),
		c(events.StreamPayments, events.PaymentRefunded),
		c(events.StreamShipments, events.ShipmentShipped, events.ShipmentDelivered),
		c(events.StreamCarts, events.CartExpired),
		c(events.StreamInventory, events.LowStock),
	}
}

// Handler decodes any of those events and notifies whoever it concerns.
func Handler(svc port.NotificationService, logger *slog.Logger) natsx.Handler {
	return func(ctx context.Context, d natsx.Delivery) error {
		ev, err := decode(d)
		if err != nil {
			return fmt.Errorf("%w: %w", natsx.ErrPermanent, err)
		}
		sent, err := svc.HandleEvent(ctx, ev)
		switch {
		case errors.Is(err, domain.ErrInvalidArgument):
			return fmt.Errorf("%w: %w", natsx.ErrPermanent, err)
		case err != nil:
			return err // retried with backoff
		case !sent:
			logger.InfoContext(ctx, "duplicate event ignored", slog.String("event_id", ev.ID))
		}
		return nil
	}
}

// decode maps each wire message to the notification's own Event.
func decode(d natsx.Delivery) (domain.Event, error) {
	var (
		msg proto.Message
		to  func() domain.Event
	)
	switch d.Subject {
	case events.OrderConfirmed:
		m := &eventsv1.OrderConfirmed{}
		msg, to = m, func() domain.Event {
			return domain.Event{ID: m.GetEventId(), Kind: domain.KindOrderConfirmed, CustomerID: m.GetCustomerId(), OrderID: m.GetOrderId(), AmountCents: m.GetTotalCents()}
		}
	case events.OrderFailed:
		m := &eventsv1.OrderFailed{}
		msg, to = m, func() domain.Event {
			return domain.Event{ID: m.GetEventId(), Kind: domain.KindOrderFailed, CustomerID: m.GetCustomerId(), OrderID: m.GetOrderId(), Reason: m.GetReason()}
		}
	case events.OrderCancelled:
		m := &eventsv1.OrderCancelled{}
		msg, to = m, func() domain.Event {
			return domain.Event{ID: m.GetEventId(), Kind: domain.KindOrderCancelled, CustomerID: m.GetCustomerId(), OrderID: m.GetOrderId()}
		}
	case events.PaymentRefunded:
		m := &eventsv1.PaymentRefunded{}
		msg, to = m, func() domain.Event {
			return domain.Event{ID: m.GetEventId(), Kind: domain.KindRefundIssued, CustomerID: m.GetCustomerId(), OrderID: m.GetOrderId(), AmountCents: m.GetAmountCents()}
		}
	case events.ShipmentShipped:
		m := &eventsv1.ShipmentShipped{}
		msg, to = m, func() domain.Event {
			return domain.Event{ID: m.GetEventId(), Kind: domain.KindOrderShipped, CustomerID: m.GetCustomerId(), OrderID: m.GetOrderId(), Carrier: m.GetCarrier(), Tracking: m.GetTrackingNumber()}
		}
	case events.ShipmentDelivered:
		m := &eventsv1.ShipmentDelivered{}
		msg, to = m, func() domain.Event {
			return domain.Event{ID: m.GetEventId(), Kind: domain.KindOrderDelivered, CustomerID: m.GetCustomerId(), OrderID: m.GetOrderId()}
		}
	case events.CartExpired:
		m := &eventsv1.CartExpired{}
		msg, to = m, func() domain.Event {
			return domain.Event{ID: m.GetEventId(), Kind: domain.KindCartExpired, CustomerID: m.GetCustomerId(), ItemCount: int(m.GetItemCount())}
		}
	case events.LowStock:
		m := &eventsv1.LowStock{}
		msg, to = m, func() domain.Event {
			return domain.Event{ID: m.GetEventId(), Kind: domain.KindLowStock, ProductID: m.GetProductId(), ProductName: m.GetName(), Stock: int(m.GetStock()), Threshold: int(m.GetThreshold())}
		}
	default:
		return domain.Event{}, fmt.Errorf("unexpected subject %q", d.Subject)
	}
	if err := proto.Unmarshal(d.Data, msg); err != nil {
		return domain.Event{}, fmt.Errorf("decode %s: %w", d.Subject, err)
	}
	return to(), nil
}
