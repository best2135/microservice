// Package eventconsumer drives the payment core from saga events.
package eventconsumer

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"google.golang.org/protobuf/proto"

	"github.com/drew/microservice/internal/payment/core/domain"
	"github.com/drew/microservice/internal/payment/core/port"
	"github.com/drew/microservice/internal/pkg/events"
	"github.com/drew/microservice/internal/pkg/natsx"
	eventsv1 "github.com/drew/microservice/pkg/pb/events/v1"
)

// Durable is the consumer name shared by every payment replica.
const Durable = "payment"

// Configs: the intent and cancellations come from order; the go-ahead to
// charge comes from inventory.
func Configs() []natsx.ConsumerConfig {
	return []natsx.ConsumerConfig{
		{Stream: events.StreamOrders, Durable: Durable, FilterSubjects: []string{events.OrderPlaced, events.OrderCancelled}},
		{Stream: events.StreamInventory, Durable: Durable, FilterSubjects: []string{events.StockReserved}},
	}
}

// Handler dispatches by subject.
func Handler(svc port.PaymentService, logger *slog.Logger) natsx.Handler {
	return func(ctx context.Context, d natsx.Delivery) error {
		var (
			p   domain.Payment
			err error
		)
		switch d.Subject {
		case events.OrderPlaced:
			var ev eventsv1.OrderPlaced
			if err := proto.Unmarshal(d.Data, &ev); err != nil {
				return fmt.Errorf("%w: decode OrderPlaced: %w", natsx.ErrPermanent, err)
			}
			p, err = svc.RecordIntent(ctx, ev.GetOrderId(), ev.GetCustomerId(), ev.GetTotalCents())
		case events.StockReserved:
			var ev eventsv1.StockReserved
			if err := proto.Unmarshal(d.Data, &ev); err != nil {
				return fmt.Errorf("%w: decode StockReserved: %w", natsx.ErrPermanent, err)
			}
			p, err = svc.Charge(ctx, ev.GetOrderId())
		case events.OrderCancelled:
			var ev eventsv1.OrderCancelled
			if err := proto.Unmarshal(d.Data, &ev); err != nil {
				return fmt.Errorf("%w: decode OrderCancelled: %w", natsx.ErrPermanent, err)
			}
			p, err = svc.Cancel(ctx, ev.GetOrderId())
		default:
			return fmt.Errorf("%w: unexpected subject %q", natsx.ErrPermanent, d.Subject)
		}
		switch {
		case errors.Is(err, domain.ErrInvalidArgument):
			return fmt.Errorf("%w: %w", natsx.ErrPermanent, err)
		case errors.Is(err, domain.ErrIntentUnknown):
			// stock_reserved overtook orders.placed (different streams aren't
			// ordered relative to each other). Retry: the intent is coming.
			return err
		case err != nil:
			return err // provider or database trouble: retry with backoff
		}
		logger.InfoContext(ctx, "payment updated", slog.String("subject", d.Subject),
			slog.String("order_id", p.OrderID), slog.String("status", string(p.Status)))
		return nil
	}
}
