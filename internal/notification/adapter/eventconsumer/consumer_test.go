package eventconsumer_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/drew/microservice/internal/notification/adapter/eventconsumer"
	"github.com/drew/microservice/internal/notification/core/domain"
	"github.com/drew/microservice/internal/notification/core/port"
	"github.com/drew/microservice/internal/pkg/events"
	"github.com/drew/microservice/internal/pkg/natsx"
	eventsv1 "github.com/drew/microservice/pkg/pb/events/v1"
)

type stubService struct {
	port.NotificationService
	got domain.Event
	err error
}

func (s *stubService) HandleEvent(_ context.Context, ev domain.Event) (bool, error) {
	s.got = ev
	return s.err == nil, s.err
}

func marshal(t *testing.T, m proto.Message) []byte {
	t.Helper()
	b, err := proto.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

var logger = slog.New(slog.NewTextHandler(io.Discard, nil))

func TestHandler_DecodesEveryEvent(t *testing.T) {
	tests := []struct {
		subject string
		msg     proto.Message
		want    domain.Event
	}{
		{events.OrderConfirmed, &eventsv1.OrderConfirmed{EventId: "e", OrderId: "o", CustomerId: "c", TotalCents: 5},
			domain.Event{ID: "e", Kind: domain.KindOrderConfirmed, OrderID: "o", CustomerID: "c", AmountCents: 5}},
		{events.OrderFailed, &eventsv1.OrderFailed{EventId: "e", OrderId: "o", CustomerId: "c", Reason: "out_of_stock"},
			domain.Event{ID: "e", Kind: domain.KindOrderFailed, OrderID: "o", CustomerID: "c", Reason: "out_of_stock"}},
		{events.OrderCancelled, &eventsv1.OrderCancelled{EventId: "e", OrderId: "o", CustomerId: "c"},
			domain.Event{ID: "e", Kind: domain.KindOrderCancelled, OrderID: "o", CustomerID: "c"}},
		{events.PaymentRefunded, &eventsv1.PaymentRefunded{EventId: "e", OrderId: "o", CustomerId: "c", AmountCents: 7},
			domain.Event{ID: "e", Kind: domain.KindRefundIssued, OrderID: "o", CustomerID: "c", AmountCents: 7}},
		{events.ShipmentShipped, &eventsv1.ShipmentShipped{EventId: "e", OrderId: "o", CustomerId: "c", Carrier: "SimPost", TrackingNumber: "SP1"},
			domain.Event{ID: "e", Kind: domain.KindOrderShipped, OrderID: "o", CustomerID: "c", Carrier: "SimPost", Tracking: "SP1"}},
		{events.ShipmentDelivered, &eventsv1.ShipmentDelivered{EventId: "e", OrderId: "o", CustomerId: "c"},
			domain.Event{ID: "e", Kind: domain.KindOrderDelivered, OrderID: "o", CustomerID: "c"}},
		{events.CartExpired, &eventsv1.CartExpired{EventId: "e", CustomerId: "c", ItemCount: 3},
			domain.Event{ID: "e", Kind: domain.KindCartExpired, CustomerID: "c", ItemCount: 3}},
		{events.LowStock, &eventsv1.LowStock{EventId: "e", ProductId: "kb", Name: "Keyboard", Stock: 4, Threshold: 5},
			domain.Event{ID: "e", Kind: domain.KindLowStock, ProductID: "kb", ProductName: "Keyboard", Stock: 4, Threshold: 5}},
	}
	for _, tt := range tests {
		t.Run(tt.subject, func(t *testing.T) {
			svc := &stubService{}
			if err := eventconsumer.Handler(svc, logger)(context.Background(), natsx.Delivery{Subject: tt.subject, Data: marshal(t, tt.msg)}); err != nil {
				t.Fatal(err)
			}
			if svc.got != tt.want {
				t.Fatalf("got %+v, want %+v", svc.got, tt.want)
			}
		})
	}
}

func TestHandler_ErrorClassification(t *testing.T) {
	good := marshal(t, &eventsv1.OrderConfirmed{EventId: "e1", OrderId: "o1", CustomerId: "alice"})
	tests := []struct {
		name          string
		subject       string
		data          []byte
		svcErr        error
		wantPermanent bool
	}{
		{"garbage payload", events.OrderConfirmed, []byte{0xff}, nil, true},
		{"unknown subject", "orders.refunded", good, nil, true},
		{"invalid event", events.OrderConfirmed, good, domain.ErrInvalidArgument, true},
		{"customer service down", events.OrderConfirmed, good, errors.New("unavailable"), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := eventconsumer.Handler(&stubService{err: tt.svcErr}, logger)(context.Background(), natsx.Delivery{Subject: tt.subject, Data: tt.data})
			if err == nil || errors.Is(err, natsx.ErrPermanent) != tt.wantPermanent {
				t.Fatalf("err = %v, want permanent=%v", err, tt.wantPermanent)
			}
		})
	}
}
