// Package eventconsumer is a driving adapter: it turns saga events from NATS
// into inventory use-case calls, exactly as httpapi and grpcserver turn
// requests into them. The core can't tell which adapter called it.
package eventconsumer

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"google.golang.org/protobuf/proto"

	"github.com/drew/microservice/internal/inventory/core/domain"
	"github.com/drew/microservice/internal/inventory/core/port"
	"github.com/drew/microservice/internal/pkg/events"
	"github.com/drew/microservice/internal/pkg/natsx"
	eventsv1 "github.com/drew/microservice/pkg/pb/events/v1"
)

// Durable is the consumer name shared by every inventory replica, on each
// stream.
const Durable = "inventory"

// Configs: reserve on orders.placed; release on orders.cancelled and, as the
// saga's compensation, on payments.failed.
func Configs() []natsx.ConsumerConfig {
	return []natsx.ConsumerConfig{
		{Stream: events.StreamOrders, Durable: Durable, FilterSubjects: []string{events.OrderPlaced, events.OrderCancelled}},
		{Stream: events.StreamPayments, Durable: Durable, FilterSubjects: []string{events.PaymentFailed}},
	}
}

// Handler dispatches by subject.
func Handler(svc port.InventoryService, logger *slog.Logger) natsx.Handler {
	return func(ctx context.Context, d natsx.Delivery) error {
		var (
			orderID string
			res     domain.Reservation
			changed bool
			err     error
		)
		switch d.Subject {
		case events.OrderPlaced:
			var ev eventsv1.OrderPlaced
			if err := proto.Unmarshal(d.Data, &ev); err != nil {
				return fmt.Errorf("%w: decode OrderPlaced: %w", natsx.ErrPermanent, err)
			}
			lines := make([]domain.StockLine, len(ev.GetLines()))
			for i, l := range ev.GetLines() {
				lines[i] = domain.StockLine{ProductID: l.GetProductId(), Quantity: int(l.GetQuantity())}
			}
			orderID = ev.GetOrderId()
			res, changed, err = svc.ReserveForOrder(ctx, orderID, lines)
		case events.OrderCancelled, events.PaymentFailed:
			orderID, err = orderIDOf(d)
			if err != nil {
				return fmt.Errorf("%w: %w", natsx.ErrPermanent, err)
			}
			res, changed, err = svc.ReleaseForOrder(ctx, orderID)
		default:
			return fmt.Errorf("%w: unexpected subject %q", natsx.ErrPermanent, d.Subject)
		}

		switch {
		case errors.Is(err, domain.ErrInvalidArgument):
			// A malformed event won't fix itself: drop it (logged by the
			// consumer) instead of retrying forever.
			return fmt.Errorf("%w: %w", natsx.ErrPermanent, err)
		case err != nil:
			return err // e.g. database down: retry with backoff
		case !changed:
			logger.InfoContext(ctx, "event already handled for this order",
				slog.String("subject", d.Subject), slog.String("order_id", orderID), slog.String("reservation", string(res.Status)))
		default:
			logger.InfoContext(ctx, "reservation updated", slog.String("subject", d.Subject),
				slog.String("order_id", orderID), slog.String("reservation", string(res.Status)), slog.String("reason", res.Reason))
		}
		return nil
	}
}

func orderIDOf(d natsx.Delivery) (string, error) {
	var msg interface {
		proto.Message
		GetOrderId() string
	}
	if d.Subject == events.OrderCancelled {
		msg = &eventsv1.OrderCancelled{}
	} else {
		msg = &eventsv1.PaymentFailed{}
	}
	if err := proto.Unmarshal(d.Data, msg); err != nil {
		return "", fmt.Errorf("decode %s: %w", d.Subject, err)
	}
	return msg.GetOrderId(), nil
}
