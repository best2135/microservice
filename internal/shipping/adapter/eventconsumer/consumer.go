// Package eventconsumer drives the shipping core from saga events.
package eventconsumer

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"google.golang.org/protobuf/proto"

	"github.com/drew/microservice/internal/pkg/events"
	"github.com/drew/microservice/internal/pkg/natsx"
	"github.com/drew/microservice/internal/shipping/core/domain"
	"github.com/drew/microservice/internal/shipping/core/port"
	eventsv1 "github.com/drew/microservice/pkg/pb/events/v1"
)

// Durable is the consumer name shared by every shipping replica.
const Durable = "shipping"

// Configs: the address comes with orders.placed; the go-ahead with
// payments.succeeded; cancellations and failures stop the parcel.
func Configs() []natsx.ConsumerConfig {
	return []natsx.ConsumerConfig{
		{Stream: events.StreamOrders, Durable: Durable, FilterSubjects: []string{events.OrderPlaced, events.OrderCancelled, events.OrderFailed}},
		{Stream: events.StreamPayments, Durable: Durable, FilterSubjects: []string{events.PaymentSucceeded}},
	}
}

type withOrderID interface {
	proto.Message
	GetOrderId() string
}

// Handler dispatches by subject.
func Handler(svc port.ShippingService, logger *slog.Logger) natsx.Handler {
	return func(ctx context.Context, d natsx.Delivery) error {
		var (
			s   domain.Shipment
			err error
		)
		switch d.Subject {
		case events.OrderPlaced:
			var ev eventsv1.OrderPlaced
			if err := proto.Unmarshal(d.Data, &ev); err != nil {
				return fmt.Errorf("%w: decode OrderPlaced: %w", natsx.ErrPermanent, err)
			}
			a := ev.GetShippingAddress()
			s, err = svc.RecordPending(ctx, ev.GetOrderId(), ev.GetCustomerId(), domain.Address{
				Name: a.GetName(), Line1: a.GetLine1(), Line2: a.GetLine2(),
				City: a.GetCity(), PostalCode: a.GetPostalCode(), Country: a.GetCountry(),
			})
		case events.PaymentSucceeded, events.OrderCancelled, events.OrderFailed:
			var msg withOrderID
			switch d.Subject {
			case events.PaymentSucceeded:
				msg = &eventsv1.PaymentSucceeded{}
			case events.OrderCancelled:
				msg = &eventsv1.OrderCancelled{}
			default:
				msg = &eventsv1.OrderFailed{}
			}
			if err := proto.Unmarshal(d.Data, msg); err != nil {
				return fmt.Errorf("%w: decode %s: %w", natsx.ErrPermanent, d.Subject, err)
			}
			if d.Subject == events.PaymentSucceeded {
				s, err = svc.Activate(ctx, msg.GetOrderId())
			} else {
				s, err = svc.Cancel(ctx, msg.GetOrderId())
			}
		default:
			return fmt.Errorf("%w: unexpected subject %q", natsx.ErrPermanent, d.Subject)
		}
		switch {
		case errors.Is(err, domain.ErrInvalidArgument):
			return fmt.Errorf("%w: %w", natsx.ErrPermanent, err)
		case err != nil:
			return err // includes ErrUnknownOrder: orders.placed is on its way
		}
		logger.InfoContext(ctx, "shipment updated", slog.String("subject", d.Subject),
			slog.String("order_id", s.OrderID), slog.String("status", string(s.Status)))
		return nil
	}
}
