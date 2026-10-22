package eventconsumer_test

import (
	"context"
	"errors"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/drew/microservice/internal/order/adapter/eventconsumer"
	"github.com/drew/microservice/internal/order/core/domain"
	"github.com/drew/microservice/internal/order/core/port"
	"github.com/drew/microservice/internal/pkg/events"
	"github.com/drew/microservice/internal/pkg/natsx"
	eventsv1 "github.com/drew/microservice/pkg/pb/events/v1"
)

type stubService struct {
	port.OrderService
	orderID string
	got     domain.SagaEvent
	err     error
}

func (s *stubService) HandleSagaEvent(_ context.Context, id string, e domain.SagaEvent) (domain.Order, domain.Outcome, error) {
	s.orderID, s.got = id, e
	return domain.Order{}, domain.Applied, s.err
}

func marshal(t *testing.T, m proto.Message) []byte {
	t.Helper()
	b, err := proto.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestHandler_TranslatesEveryEvent(t *testing.T) {
	tests := []struct {
		subject string
		msg     proto.Message
		want    domain.SagaEvent
	}{
		{events.StockReserved, &eventsv1.StockReserved{OrderId: "o1"}, domain.SagaEvent{Kind: domain.StockReserved}},
		{events.StockRejected, &eventsv1.StockRejected{OrderId: "o1", Reason: "out_of_stock"}, domain.SagaEvent{Kind: domain.StockRejected, Reason: "out_of_stock"}},
		{events.PaymentSucceeded, &eventsv1.PaymentSucceeded{OrderId: "o1"}, domain.SagaEvent{Kind: domain.PaymentSucceeded}},
		{events.PaymentFailed, &eventsv1.PaymentFailed{OrderId: "o1", Reason: "card expired"}, domain.SagaEvent{Kind: domain.PaymentFailed, Reason: domain.ReasonPaymentDeclined}},
		{events.ShipmentShipped, &eventsv1.ShipmentShipped{OrderId: "o1"}, domain.SagaEvent{Kind: domain.Shipped}},
		{events.ShipmentDelivered, &eventsv1.ShipmentDelivered{OrderId: "o1"}, domain.SagaEvent{Kind: domain.Delivered}},
	}
	for _, tt := range tests {
		t.Run(tt.subject, func(t *testing.T) {
			svc := &stubService{}
			if err := eventconsumer.Handler(svc)(context.Background(), natsx.Delivery{Subject: tt.subject, Data: marshal(t, tt.msg)}); err != nil {
				t.Fatal(err)
			}
			if svc.orderID != "o1" || svc.got != tt.want {
				t.Fatalf("got %s %+v, want o1 %+v", svc.orderID, svc.got, tt.want)
			}
		})
	}
}

func TestHandler_ErrorClassification(t *testing.T) {
	good := marshal(t, &eventsv1.StockReserved{OrderId: "o1"})
	tests := []struct {
		name          string
		subject       string
		data          []byte
		svcErr        error
		wantPermanent bool
	}{
		{"garbage", events.StockReserved, []byte{0xff}, nil, true},
		{"no order id", events.StockReserved, marshal(t, &eventsv1.StockReserved{}), nil, true},
		{"unknown subject", "inventory.restocked", good, nil, true},
		{"unknown order", events.StockReserved, good, domain.ErrNotFound, true},
		{"conflict that didn't settle", events.StockReserved, good, domain.ErrConflict, false},
		{"database down", events.StockReserved, good, errors.New("connection refused"), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := eventconsumer.Handler(&stubService{err: tt.svcErr})(context.Background(), natsx.Delivery{Subject: tt.subject, Data: tt.data})
			if err == nil || errors.Is(err, natsx.ErrPermanent) != tt.wantPermanent {
				t.Fatalf("err = %v, want permanent=%v", err, tt.wantPermanent)
			}
		})
	}
}

func TestConfigs_CoverEverySagaSubject(t *testing.T) {
	var subjects []string
	for _, c := range eventconsumer.Configs() {
		subjects = append(subjects, c.FilterSubjects...)
	}
	if len(subjects) != 6 {
		t.Fatalf("subjects = %v, want the 6 participant events", subjects)
	}
}
