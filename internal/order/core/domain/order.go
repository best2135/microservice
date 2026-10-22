// Package domain holds the order business model: entities, invariants, the
// lifecycle state machine and sentinel errors. Standard library only.
package domain

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// Sentinel errors. Driving adapters map these to HTTP status codes; driven
// adapters translate remote failures into them.
var (
	ErrNotFound             = errors.New("order not found")
	ErrInvalidArgument      = errors.New("invalid argument")
	ErrInvalidState         = errors.New("invalid order state")
	ErrConflict             = errors.New("order was modified concurrently")
	ErrOrderExists          = errors.New("order already exists")
	ErrProductNotFound      = errors.New("product not found")
	ErrInventoryUnavailable = errors.New("inventory service unavailable")
	ErrNoShippingAddress    = errors.New("no shipping address")
	ErrCustomerUnavailable  = errors.New("customer service unavailable")
	ErrCouponInvalid        = errors.New("coupon cannot be used")
	ErrCouponExhausted      = errors.New("coupon has no redemptions left")
	ErrCouponExists         = errors.New("coupon already exists")
	ErrForbidden            = errors.New("forbidden")
)

// Business limits.
const (
	MaxLines       = 50
	MaxQuantity    = 100
	maxCustomerLen = 64
)

// Line is a requested quantity of a product, before pricing.
type Line struct {
	ProductID string
	Quantity  int
}

// ProductQuote is the order context's view of a product: just what it needs
// to price a line. The inventory service owns the full product.
type ProductQuote struct {
	ID         string
	Name       string
	PriceCents int64
}

// Item is a priced order line. The price is captured at order time so later
// price changes don't rewrite history.
type Item struct {
	ProductID      string
	Name           string
	Quantity       int
	UnitPriceCents int64
}

// SubtotalCents is quantity x unit price.
func (i Item) SubtotalCents() int64 { return int64(i.Quantity) * i.UnitPriceCents }

// Address is where an order ships. The order keeps its own copy (a
// snapshot): moving house later doesn't redirect parcels already sent.
type Address struct {
	Name       string
	Line1      string
	Line2      string
	City       string
	PostalCode string
	Country    string
}

// Discount is a coupon applied to an order, with the amount it took off.
type Discount struct {
	CouponCode string
	Cents      int64
}

// Order is the aggregate root.
type Order struct {
	ID              string
	CustomerID      string
	Items           []Item
	ShippingAddress Address
	Discount        Discount // zero value: no coupon
	Status          Status
	FailureReason   string // set when Status is FAILED
	// Version counts saves. A save only succeeds if nobody saved the order
	// since it was loaded (optimistic locking), see ErrConflict.
	Version   int
	CreatedAt time.Time
	UpdatedAt time.Time
}

// ValidateRequest checks the parts of an order request that need no external
// data, so we fail fast before calling other services.
func ValidateRequest(customerID string, lines []Line) error {
	customerID = strings.TrimSpace(customerID)
	switch {
	case customerID == "":
		return fmt.Errorf("%w: customer_id is required", ErrInvalidArgument)
	case len(customerID) > maxCustomerLen:
		return fmt.Errorf("%w: customer_id must be at most %d characters", ErrInvalidArgument, maxCustomerLen)
	case len(lines) == 0:
		return fmt.Errorf("%w: at least one item is required", ErrInvalidArgument)
	case len(lines) > MaxLines:
		return fmt.Errorf("%w: at most %d items are allowed", ErrInvalidArgument, MaxLines)
	}
	seen := make(map[string]bool, len(lines))
	for i, l := range lines {
		switch {
		case l.ProductID == "":
			return fmt.Errorf("%w: items[%d].product_id is required", ErrInvalidArgument, i)
		case l.Quantity < 1 || l.Quantity > MaxQuantity:
			return fmt.Errorf("%w: items[%d].quantity must be between 1 and %d", ErrInvalidArgument, i, MaxQuantity)
		case seen[l.ProductID]:
			return fmt.Errorf("%w: product %s is listed more than once", ErrInvalidArgument, l.ProductID)
		}
		seen[l.ProductID] = true
	}
	return nil
}

// NewOrder creates a PENDING order from priced items: the start of the saga.
func NewOrder(id, customerID string, items []Item, now time.Time) (Order, error) {
	lines := make([]Line, len(items))
	for i, it := range items {
		lines[i] = Line{ProductID: it.ProductID, Quantity: it.Quantity}
		if it.UnitPriceCents <= 0 {
			return Order{}, fmt.Errorf("%w: product %s has no valid price", ErrInvalidArgument, it.ProductID)
		}
	}
	if id == "" {
		return Order{}, fmt.Errorf("%w: id is required", ErrInvalidArgument)
	}
	if err := ValidateRequest(customerID, lines); err != nil {
		return Order{}, err
	}
	return Order{
		ID:         id,
		CustomerID: strings.TrimSpace(customerID),
		Items:      items,
		Status:     StatusPending,
		CreatedAt:  now,
		UpdatedAt:  now,
	}, nil
}

// SubtotalCents sums every item's subtotal, before any discount.
func (o Order) SubtotalCents() int64 {
	var total int64
	for _, it := range o.Items {
		total += it.SubtotalCents()
	}
	return total
}

// TotalCents is what the customer pays: subtotal minus discount.
func (o Order) TotalCents() int64 { return o.SubtotalCents() - o.Discount.Cents }

// ApplyCoupon takes c's discount off this order.
func (o *Order) ApplyCoupon(c Coupon, now time.Time) error {
	cents, err := c.DiscountFor(o.SubtotalCents(), now)
	if err != nil {
		return err
	}
	o.Discount = Discount{CouponCode: c.Code, Cents: cents}
	return nil
}

// Lines returns the product quantities held by the order.
func (o Order) Lines() []Line {
	lines := make([]Line, len(o.Items))
	for i, it := range o.Items {
		lines[i] = Line{ProductID: it.ProductID, Quantity: it.Quantity}
	}
	return lines
}

// Actor is the caller, as established by the driving adapter's
// authentication. The core decides what an actor may do; it never sees tokens.
type Actor struct {
	ID    string
	Admin bool
}

// VisibleTo reports whether a may see and act on the order: its customer, or
// an admin. Callers report invisible orders as not found, so other customers
// can't even learn that an order ID exists.
func (o Order) VisibleTo(a Actor) bool { return a.Admin || (a.ID != "" && a.ID == o.CustomerID) }
