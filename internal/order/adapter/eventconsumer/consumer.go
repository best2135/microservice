// Package eventconsumer is order's driving adapter for the saga: it turns the
// participants' events (inventory, payments, shipments) into
// HandleSagaEvent calls on the core.
package eventconsumer

import (
	"context"
	"errors"
	"fmt"

	"google.golang.org/protobuf/proto"

	"github.com/drew/microservice/internal/order/core/domain"
	"github.com/drew/microservice/internal/order/core/port"
	"github.com/drew/microservice/internal/pkg/events"
	"github.com/drew/microservice/internal/pkg/natsx"
	eventsv1 "github.com/drew/microservice/pkg/pb/events/v1"
)

// Durable is the consumer name shared by every order replica, on each stream.
const Durable = "order"

// Configs lists one consumer per stream order listens to.
func Configs() []natsx.ConsumerConfig {
	c := func(stream string, subjects ...string) natsx.ConsumerConfig {
		return natsx.ConsumerConfig{Stream: stream, Durable: Durable, FilterSubjects: subjects}
	}
	return []natsx.ConsumerConfig{
		c(events.StreamInventory, events.StockReserved, events.StockRejected),
		c(events.StreamPayments, events.PaymentSucceeded, events.PaymentFailed),
		c(events.StreamShipments, events.ShipmentShipped, events.ShipmentDelivered),
	}
}

// Handler applies one participant event to its order.
func Handler(svc port.OrderService) natsx.Handler {
	return func(ctx context.Context, d natsx.Delivery) error {
		orderID, ev, err := decode(d)
		if err != nil {
			return fmt.Errorf("%w: %w", natsx.ErrPermanent, err)
		}
		_, _, err = svc.HandleSagaEvent(ctx, orderID, ev)
		switch {
		case errors.Is(err, domain.ErrNotFound):
			// Orders are saved before their events exist, so an unknown order
			// means a bad message, not a race.
			return fmt.Errorf("%w: %w", natsx.ErrPermanent, err)
		case err != nil:
			return err // database down, or a conflict that didn't settle: retry
		}
		return nil
	}
}

// decode maps each wire message to the order's own terms.
func decode(d natsx.Delivery) (string, domain.SagaEvent, error) {
	var (
		msg interface {
			proto.Message
			GetOrderId() string
		}
		ev domain.SagaEvent
	)
	switch d.Subject {
	case events.StockReserved:
		msg, ev = &eventsv1.StockReserved{}, domain.SagaEvent{Kind: domain.StockReserved}
	case events.StockRejected:
		msg, ev = &eventsv1.StockRejected{}, domain.SagaEvent{Kind: domain.StockRejected}
	case events.PaymentSucceeded:
		msg, ev = &eventsv1.PaymentSucceeded{}, domain.SagaEvent{Kind: domain.PaymentSucceeded}
	case events.PaymentFailed:
		// The provider's own reason is for payment's logs; to the order it's
		// simply declined.
		msg, ev = &eventsv1.PaymentFailed{}, domain.SagaEvent{Kind: domain.PaymentFailed, Reason: domain.ReasonPaymentDeclined}
	case events.ShipmentShipped:
		msg, ev = &eventsv1.ShipmentShipped{}, domain.SagaEvent{Kind: domain.Shipped}
	case events.ShipmentDelivered:
		msg, ev = &eventsv1.ShipmentDelivered{}, domain.SagaEvent{Kind: domain.Delivered}
	default:
		return "", domain.SagaEvent{}, fmt.Errorf("unexpected subject %q", d.Subject)
	}
	if err := proto.Unmarshal(d.Data, msg); err != nil {
		return "", domain.SagaEvent{}, fmt.Errorf("decode %s: %w", d.Subject, err)
	}
	if msg.GetOrderId() == "" {
		return "", domain.SagaEvent{}, fmt.Errorf("%s without order_id", d.Subject)
	}
	if rejected, ok := msg.(*eventsv1.StockRejected); ok {
		ev.Reason = rejected.GetReason()
	}
	return msg.GetOrderId(), ev, nil
}
