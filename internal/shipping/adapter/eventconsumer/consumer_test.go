package eventconsumer_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/drew/microservice/internal/pkg/events"
	"github.com/drew/microservice/internal/pkg/natsx"
	"github.com/drew/microservice/internal/shipping/adapter/eventconsumer"
	"github.com/drew/microservice/internal/shipping/core/domain"
	"github.com/drew/microservice/internal/shipping/core/port"
	eventsv1 "github.com/drew/microservice/pkg/pb/events/v1"
)

type stub struct {
	port.ShippingService
	calls []string
	err   error
}

func (s *stub) RecordPending(_ context.Context, id, _ string, a domain.Address) (domain.Shipment, error) {
	s.calls = append(s.calls, "pending:"+id+":"+a.City)
	return domain.Shipment{}, s.err
}
func (s *stub) Activate(_ context.Context, id string) (domain.Shipment, error) {
	s.calls = append(s.calls, "activate:"+id)
	return domain.Shipment{}, s.err
}
func (s *stub) Cancel(_ context.Context, id string) (domain.Shipment, error) {
	s.calls = append(s.calls, "cancel:"+id)
	return domain.Shipment{}, s.err
}

func data(t *testing.T, m proto.Message) []byte {
	b, err := proto.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

var logger = slog.New(slog.NewTextHandler(io.Discard, nil))

func TestRoutes(t *testing.T) {
	s := &stub{}
	h := eventconsumer.Handler(s, logger)
	for _, d := range []natsx.Delivery{
		{Subject: events.OrderPlaced, Data: data(t, &eventsv1.OrderPlaced{OrderId: "o1", ShippingAddress: &eventsv1.Address{City: "Berlin"}})},
		{Subject: events.PaymentSucceeded, Data: data(t, &eventsv1.PaymentSucceeded{OrderId: "o1"})},
		{Subject: events.OrderCancelled, Data: data(t, &eventsv1.OrderCancelled{OrderId: "o2"})},
		{Subject: events.OrderFailed, Data: data(t, &eventsv1.OrderFailed{OrderId: "o3"})},
	} {
		if err := h(context.Background(), d); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{"pending:o1:Berlin", "activate:o1", "cancel:o2", "cancel:o3"}
	for i := range want {
		if s.calls[i] != want[i] {
			t.Fatalf("calls = %v, want %v", s.calls, want)
		}
	}
}

func TestErrors(t *testing.T) {
	paid := data(t, &eventsv1.PaymentSucceeded{OrderId: "o1"})
	for name, tt := range map[string]struct {
		data      []byte
		err       error
		permanent bool
	}{
		"garbage":        {[]byte{0xff}, nil, true},
		"invalid":        {paid, domain.ErrInvalidArgument, true},
		"placed not yet": {paid, domain.ErrUnknownOrder, false},
		"database down":  {paid, errors.New("refused"), false},
	} {
		t.Run(name, func(t *testing.T) {
			err := eventconsumer.Handler(&stub{err: tt.err}, logger)(context.Background(), natsx.Delivery{Subject: events.PaymentSucceeded, Data: tt.data})
			if err == nil || errors.Is(err, natsx.ErrPermanent) != tt.permanent {
				t.Fatalf("err = %v, want permanent=%v", err, tt.permanent)
			}
		})
	}
}
