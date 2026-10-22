package orderevents_test

import (
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"google.golang.org/protobuf/proto"

	"github.com/drew/microservice/internal/gateway/adapter/orderevents"
	"github.com/drew/microservice/internal/pkg/events"
	"github.com/drew/microservice/internal/pkg/natsx/natstest"
	eventsv1 "github.com/drew/microservice/pkg/pb/events/v1"
)

func mustMarshal(t *testing.T, m proto.Message) []byte {
	t.Helper()
	b, err := proto.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestOrderID(t *testing.T) {
	for subject, msg := range map[string]proto.Message{
		events.OrderPlaced:       &eventsv1.OrderPlaced{OrderId: "o1"},
		events.StockReserved:     &eventsv1.StockReserved{OrderId: "o1"},
		events.PaymentRefunded:   &eventsv1.PaymentRefunded{OrderId: "o1"},
		events.ShipmentDelivered: &eventsv1.ShipmentDelivered{OrderId: "o1"},
	} {
		id, ok, err := orderevents.OrderID(subject, mustMarshal(t, msg))
		if err != nil || !ok || id != "o1" {
			t.Errorf("%s: %q %v %v", subject, id, ok, err)
		}
	}
	if _, ok, err := orderevents.OrderID(events.LowStock, mustMarshal(t, &eventsv1.LowStock{ProductId: "kb"})); ok || err != nil {
		t.Errorf("low_stock is about a product, not an order: ok=%v err=%v", ok, err)
	}
	if _, _, err := orderevents.OrderID(events.OrderPlaced, []byte{0xff, 0xff}); err == nil {
		t.Error("garbage decoded without error")
	}
}

func TestListen(t *testing.T) {
	srv := natstest.Start(t)
	nc, err := nats.Connect(srv.URL())
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()

	got := make(chan string, 10)
	stop, err := orderevents.Listen(nc, func(id string) { got <- id }, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if err := nc.Flush(); err != nil {
		t.Fatal(err)
	}

	pub := func(subject string, m proto.Message) {
		if err := nc.Publish(subject, mustMarshal(t, m)); err != nil {
			t.Fatal(err)
		}
	}
	pub(events.LowStock, &eventsv1.LowStock{ProductId: "kb"}) // ignored
	_ = nc.Publish(events.PaymentFailed, []byte{0xff})        // logged, ignored
	pub(events.ShipmentShipped, &eventsv1.ShipmentShipped{OrderId: "o7"})

	select {
	case id := <-got:
		if id != "o7" {
			t.Fatalf("notified %q, want o7", id)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no notification")
	}

	if err := stop(); err != nil {
		t.Fatal(err)
	}
	pub(events.OrderCancelled, &eventsv1.OrderCancelled{OrderId: "o8"})
	_ = nc.Flush()
	select {
	case id := <-got:
		t.Fatalf("notified %q after stop", id)
	case <-time.After(100 * time.Millisecond):
	}
}
