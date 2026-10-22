package eventconsumer_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/drew/microservice/internal/payment/adapter/eventconsumer"
	"github.com/drew/microservice/internal/payment/core/domain"
	"github.com/drew/microservice/internal/payment/core/port"
	"github.com/drew/microservice/internal/pkg/events"
	"github.com/drew/microservice/internal/pkg/natsx"
	eventsv1 "github.com/drew/microservice/pkg/pb/events/v1"
)

type stub struct {
	port.PaymentService
	calls []string
	err   error
}

func (s *stub) RecordIntent(_ context.Context, id, customer string, amount int64) (domain.Payment, error) {
	s.calls = append(s.calls, "intent:"+id+":"+customer)
	return domain.Payment{}, s.err
}
func (s *stub) Charge(_ context.Context, id string) (domain.Payment, error) {
	s.calls = append(s.calls, "charge:"+id)
	return domain.Payment{}, s.err
}
func (s *stub) Cancel(_ context.Context, id string) (domain.Payment, error) {
	s.calls = append(s.calls, "cancel:"+id)
	return domain.Payment{}, s.err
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
		{Subject: events.OrderPlaced, Data: data(t, &eventsv1.OrderPlaced{OrderId: "o1", CustomerId: "alice", TotalCents: 100})},
		{Subject: events.StockReserved, Data: data(t, &eventsv1.StockReserved{OrderId: "o1"})},
		{Subject: events.OrderCancelled, Data: data(t, &eventsv1.OrderCancelled{OrderId: "o1"})},
	} {
		if err := h(context.Background(), d); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{"intent:o1:alice", "charge:o1", "cancel:o1"}
	if len(s.calls) != 3 || s.calls[0] != want[0] || s.calls[1] != want[1] || s.calls[2] != want[2] {
		t.Fatalf("calls = %v, want %v", s.calls, want)
	}
}

func TestErrors(t *testing.T) {
	reserved := data(t, &eventsv1.StockReserved{OrderId: "o1"})
	for name, tt := range map[string]struct {
		data      []byte
		err       error
		permanent bool
	}{
		"garbage":          {[]byte{0xff}, nil, true},
		"invalid":          {reserved, domain.ErrInvalidArgument, true},
		"intent not yet":   {reserved, domain.ErrIntentUnknown, false},
		"provider timeout": {reserved, errors.New("timeout"), false},
	} {
		t.Run(name, func(t *testing.T) {
			err := eventconsumer.Handler(&stub{err: tt.err}, logger)(context.Background(), natsx.Delivery{Subject: events.StockReserved, Data: tt.data})
			if err == nil || errors.Is(err, natsx.ErrPermanent) != tt.permanent {
				t.Fatalf("err = %v, want permanent=%v", err, tt.permanent)
			}
		})
	}
}
