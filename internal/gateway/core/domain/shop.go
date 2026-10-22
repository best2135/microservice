// Package domain is the gateway's view of the shop: the shapes clients see,
// assembled from several services. The gateway owns no data; these are read
// models, and every rule about them (who may see an order, whether stock
// suffices) stays in the service that owns it.
package domain

import (
	"errors"
	"fmt"
	"time"
)

// Errors a backend call can fail with. Adapters translate transport
// failures into these, so the GraphQL layer can map them to error codes
// without knowing which service answered.
var (
	ErrUnauthenticated = errors.New("unauthenticated")
	ErrForbidden       = errors.New("forbidden")
	ErrNotFound        = errors.New("not found")
	ErrInvalidInput    = errors.New("invalid input")
	ErrConflict        = errors.New("conflict")
	ErrUnavailable     = errors.New("temporarily unavailable")
)

// BackendError carries a service's own explanation ("coupon used up") next
// to the error kind, so clients see the real reason.
type BackendError struct {
	Kind   error  // one of the Err* values above
	Detail string // the service's message, safe to show
}

func (e *BackendError) Error() string {
	if e.Detail == "" {
		return e.Kind.Error()
	}
	return fmt.Sprintf("%s: %s", e.Kind, e.Detail)
}

func (e *BackendError) Unwrap() error { return e.Kind }

// Product is a catalogue entry with its current price and stock.
type Product struct {
	ID                string
	Name              string
	PriceCents        int64
	Stock             int
	LowStockThreshold int // 0: no low-stock alerts
}

// LowStock reports whether the product is at or below its alert threshold.
func (p Product) LowStock() bool { return p.LowStockThreshold > 0 && p.Stock <= p.LowStockThreshold }

type Address struct {
	Name, Line1, Line2, City, PostalCode, Country string
}

type Customer struct {
	ID              string
	Name            string
	Email           string
	ShippingAddress *Address // nil until the customer adds one
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

// OrderStatus mirrors the order service's state machine.
type OrderStatus string

const (
	OrderPending         OrderStatus = "PENDING"
	OrderAwaitingPayment OrderStatus = "AWAITING_PAYMENT"
	OrderConfirmed       OrderStatus = "CONFIRMED"
	OrderShipped         OrderStatus = "SHIPPED"
	OrderDelivered       OrderStatus = "DELIVERED"
	OrderCancelled       OrderStatus = "CANCELLED"
	OrderFailed          OrderStatus = "FAILED"
)

// Terminal reports whether the order can't change status any more.
func (s OrderStatus) Terminal() bool {
	return s == OrderDelivered || s == OrderCancelled || s == OrderFailed
}

type Order struct {
	ID              string
	CustomerID      string
	Status          OrderStatus
	FailureReason   string
	Items           []OrderItem
	SubtotalCents   int64
	CouponCode      string
	DiscountCents   int64
	TotalCents      int64
	ShippingAddress Address
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

// OrderItem keeps the name and price at the time of ordering.
type OrderItem struct {
	ProductID      string
	Name           string
	Quantity       int
	UnitPriceCents int64
	SubtotalCents  int64
}

// PaymentStatus mirrors the payment service's state machine.
type PaymentStatus string

const (
	PaymentAwaitingStock PaymentStatus = "AWAITING_STOCK"
	PaymentCharged       PaymentStatus = "CHARGED"
	PaymentDeclined      PaymentStatus = "DECLINED"
	PaymentRefunded      PaymentStatus = "REFUNDED"
	PaymentCancelled     PaymentStatus = "CANCELLED"
)

// Payment is the payment service's record for an order.
type Payment struct {
	OrderID       string
	Status        PaymentStatus
	AmountCents   int64
	ProviderRef   string
	FailureReason string
	UpdatedAt     time.Time
}

// ShipmentStatus mirrors the shipping service's state machine.
type ShipmentStatus string

const (
	ShipmentAwaitingPayment ShipmentStatus = "AWAITING_PAYMENT"
	ShipmentPacking         ShipmentStatus = "PACKING"
	ShipmentShipped         ShipmentStatus = "SHIPPED"
	ShipmentDelivered       ShipmentStatus = "DELIVERED"
	ShipmentCancelled       ShipmentStatus = "CANCELLED"
)

// Shipment is the shipping service's record for an order.
type Shipment struct {
	OrderID        string
	Status         ShipmentStatus
	Carrier        string
	TrackingNumber string
	NextStepAt     *time.Time
	UpdatedAt      time.Time
}

type Cart struct {
	Items         []CartItem
	CouponCode    string
	SubtotalCents int64
	UpdatedAt     time.Time
}

// CartItem is priced at the current catalogue price.
type CartItem struct {
	ProductID      string
	Name           string
	Quantity       int
	UnitPriceCents int64
	SubtotalCents  int64
}

type Notification struct {
	ID        string
	OrderID   string
	Kind      string
	Message   string
	CreatedAt time.Time
}

type Coupon struct {
	Code             string
	PercentOff       int
	AmountOffCents   int64
	MinSubtotalCents int64
	ExpiresAt        time.Time
	MaxRedemptions   int
	Redemptions      int
}

// Route says which service owns a REST path prefix. The gateway exposes
// exactly these; anything else (probes, internal endpoints) stays private.
type Route struct {
	Prefix  string
	Service string
}

// Routes is the public REST surface, by owning service.
var Routes = []Route{
	{"/v1/orders", "order"},
	{"/v1/coupons", "order"},
	{"/v1/products", "inventory"},
	{"/v1/cart", "cart"},
	{"/v1/customers", "customer"},
	{"/v1/payments", "payment"},
	{"/v1/shipments", "shipping"},
	{"/v1/notifications", "notification"},
}

// ---- inputs -------------------------------------------------------------------

type ProfileInput struct {
	Name            string
	Email           string
	ShippingAddress *Address
}

type OrderLine struct {
	ProductID string
	Quantity  int
}

type PlaceOrderInput struct {
	Items          []OrderLine
	CouponCode     string
	IdempotencyKey string // optional: makes placing safe to retry
}

type ProductInput struct {
	Name              string
	PriceCents        int64
	Stock             int
	LowStockThreshold *int // nil: the inventory service's default
}
