// Package events names every stream and subject in the system. Payloads are
// protobuf messages from api/proto/events/v1.
//
// Each producer owns exactly one stream and creates it (StreamConfig) before
// it publishes; NATS permissions let only that producer publish to it.
package events

import (
	"time"

	"github.com/nats-io/nats.go/jetstream"
)

// Stream ORDERS, produced by order.
const (
	StreamOrders   = "ORDERS"
	OrderPlaced    = "orders.placed"
	OrderConfirmed = "orders.confirmed"
	OrderFailed    = "orders.failed"
	OrderCancelled = "orders.cancelled"
)

// Stream INVENTORY, produced by inventory.
const (
	StreamInventory = "INVENTORY"
	StockReserved   = "inventory.stock_reserved"
	StockRejected   = "inventory.stock_rejected"
	LowStock        = "inventory.low_stock"
)

// Stream PAYMENTS, produced by payment.
const (
	StreamPayments   = "PAYMENTS"
	PaymentSucceeded = "payments.succeeded"
	PaymentFailed    = "payments.failed"
	PaymentRefunded  = "payments.refunded"
)

// Stream SHIPMENTS, produced by shipping.
const (
	StreamShipments   = "SHIPMENTS"
	ShipmentShipped   = "shipments.shipped"
	ShipmentDelivered = "shipments.delivered"
)

// Stream CARTS, produced by cart.
const (
	StreamCarts = "CARTS"
	CartExpired = "carts.expired"
)

var subjects = map[string]string{
	StreamOrders:    "orders.>",
	StreamInventory: "inventory.>",
	StreamPayments:  "payments.>",
	StreamShipments: "shipments.>",
	StreamCarts:     "carts.>",
}

// StreamConfig describes stream name. Messages are kept for a week whether
// or not they've been consumed, so a new consumer can replay history and one
// that was down catches up.
func StreamConfig(name string) jetstream.StreamConfig {
	return jetstream.StreamConfig{
		Name:      name,
		Subjects:  []string{subjects[name]},
		Storage:   jetstream.FileStorage,
		Retention: jetstream.LimitsPolicy,
		MaxAge:    7 * 24 * time.Hour,
		// Re-publishes of the same Nats-Msg-Id within this window are dropped.
		Duplicates: 2 * time.Minute,
	}
}
