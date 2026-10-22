// Package orderevents listens to the services' events and reports which
// order each one is about, to drive live subscriptions.
//
// It uses plain core-NATS subscriptions, not JetStream consumers: messages
// published to a stream's subjects are also delivered to ordinary
// subscribers. The gateway wants "something just happened", not a durable
// backlog to replay after a restart (nobody was watching then), so it needs
// no consumer state and its NATS user may only subscribe.
package orderevents

import (
	"errors"
	"fmt"
	"log/slog"

	"github.com/nats-io/nats.go"
	"google.golang.org/protobuf/proto"

	"github.com/drew/microservice/internal/pkg/events"
	eventsv1 "github.com/drew/microservice/pkg/pb/events/v1"
)

// orderEvent is satisfied by every generated event message about an order.
type orderEvent interface {
	proto.Message
	GetOrderId() string
}

// decoders lists the events that can change what a customer sees about an
// order, with the message type to decode each one into.
var decoders = map[string]func() orderEvent{
	events.OrderPlaced:       func() orderEvent { return &eventsv1.OrderPlaced{} },
	events.OrderConfirmed:    func() orderEvent { return &eventsv1.OrderConfirmed{} },
	events.OrderFailed:       func() orderEvent { return &eventsv1.OrderFailed{} },
	events.OrderCancelled:    func() orderEvent { return &eventsv1.OrderCancelled{} },
	events.StockReserved:     func() orderEvent { return &eventsv1.StockReserved{} },
	events.StockRejected:     func() orderEvent { return &eventsv1.StockRejected{} },
	events.PaymentSucceeded:  func() orderEvent { return &eventsv1.PaymentSucceeded{} },
	events.PaymentFailed:     func() orderEvent { return &eventsv1.PaymentFailed{} },
	events.PaymentRefunded:   func() orderEvent { return &eventsv1.PaymentRefunded{} },
	events.ShipmentShipped:   func() orderEvent { return &eventsv1.ShipmentShipped{} },
	events.ShipmentDelivered: func() orderEvent { return &eventsv1.ShipmentDelivered{} },
}

// OrderID decodes msg and returns the order it is about; ok is false for
// subjects that aren't about an order (inventory.low_stock).
func OrderID(subject string, data []byte) (id string, ok bool, err error) {
	newMsg, known := decoders[subject]
	if !known {
		return "", false, nil
	}
	m := newMsg()
	if err := proto.Unmarshal(data, m); err != nil {
		return "", false, fmt.Errorf("decode %s: %w", subject, err)
	}
	return m.GetOrderId(), m.GetOrderId() != "", nil
}

// Listen subscribes to every subject in decoders and calls notify with the
// order each event is about. The returned function unsubscribes.
func Listen(nc *nats.Conn, notify func(orderID string), logger *slog.Logger) (stop func() error, err error) {
	handle := func(m *nats.Msg) {
		id, ok, err := OrderID(m.Subject, m.Data)
		switch {
		case err != nil:
			logger.Warn("undecodable event", slog.String("subject", m.Subject), slog.Any("error", err))
		case ok:
			notify(id)
		}
	}
	var subs []*nats.Subscription
	stop = func() error {
		var errs []error
		for _, s := range subs {
			errs = append(errs, s.Unsubscribe())
		}
		return errors.Join(errs...)
	}
	for subject := range decoders {
		s, err := nc.Subscribe(subject, handle)
		if err != nil {
			_ = stop()
			return nil, fmt.Errorf("subscribe %s: %w", subject, err)
		}
		subs = append(subs, s)
	}
	return stop, nil
}
