package eventconsumer_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/drew/microservice/internal/inventory/adapter/eventconsumer"
	"github.com/drew/microservice/internal/inventory/core/domain"
	"github.com/drew/microservice/internal/inventory/core/port"
	"github.com/drew/microservice/internal/pkg/events"
	"github.com/drew/microservice/internal/pkg/natsx"
	eventsv1 "github.com/drew/microservice/pkg/pb/events/v1"
)

// stubService embeds the interface: only the reservation calls may be made.
type stubService struct {
	port.InventoryService
	reserved, released string
	lines              []domain.StockLine
	err                error
}

func (s *stubService) ReserveForOrder(_ context.Context, id string, lines []domain.StockLine) (domain.Reservation, bool, error) {
	s.reserved, s.lines = id, lines
	return domain.Reservation{}, true, s.err
}

func (s *stubService) ReleaseForOrder(_ context.Context, id string) (domain.Reservation, bool, error) {
	s.released = id
	return domain.Reservation{}, true, s.err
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

func TestHandler_Routes(t *testing.T) {
	placed := marshal(t, &eventsv1.OrderPlaced{OrderId: "o1", Lines: []*eventsv1.OrderLine{{ProductId: "kb", Quantity: 2}}})
	svc := &stubService{}
	h := eventconsumer.Handler(svc, logger)

	if err := h(context.Background(), natsx.Delivery{Subject: events.OrderPlaced, Data: placed}); err != nil {
		t.Fatal(err)
	}
	if svc.reserved != "o1" || len(svc.lines) != 1 || svc.lines[0] != (domain.StockLine{ProductID: "kb", Quantity: 2}) {
		t.Fatalf("reserve got %s %+v", svc.reserved, svc.lines)
	}
	for _, d := range []natsx.Delivery{
		{Subject: events.OrderCancelled, Data: marshal(t, &eventsv1.OrderCancelled{OrderId: "o2"})},
		{Subject: events.PaymentFailed, Data: marshal(t, &eventsv1.PaymentFailed{OrderId: "o3"})},
	} {
		if err := h(context.Background(), d); err != nil {
			t.Fatal(err)
		}
	}
	if svc.released != "o3" {
		t.Fatalf("release got %s", svc.released)
	}
}

func TestHandler_ErrorClassification(t *testing.T) {
	good := marshal(t, &eventsv1.OrderCancelled{OrderId: "o1"})
	tests := []struct {
		name          string
		subject       string
		data          []byte
		svcErr        error
		wantPermanent bool
	}{
		{"undecodable", events.OrderPlaced, []byte{0xff, 0xff}, nil, true},
		{"unknown subject", "orders.refunded", good, nil, true},
		{"invalid order", events.OrderCancelled, good, domain.ErrInvalidArgument, true},
		{"database down", events.OrderCancelled, good, errors.New("connection refused"), false},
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
