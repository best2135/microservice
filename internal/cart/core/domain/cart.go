// Package domain holds the shopping cart model. Standard library only.
package domain

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

var (
	ErrNotFound        = errors.New("cart not found")
	ErrInvalidArgument = errors.New("invalid argument")
	ErrConflict        = errors.New("cart was modified concurrently")
	ErrEmptyCart       = errors.New("cart is empty")
	ErrProductNotFound = errors.New("product not found")
	// ErrUnavailable: a service the cart depends on can't be reached.
	ErrUnavailable = errors.New("dependency unavailable")
	// ErrCheckoutRejected: the order service refused the order for a
	// reason the customer can fix (no address, unusable coupon).
	ErrCheckoutRejected = errors.New("checkout rejected")
	// ErrCouponExhausted: the coupon has no uses left.
	ErrCouponExhausted = errors.New("coupon has no redemptions left")
)

// Limits match the order service's, so a cart that fits can be checked out.
const (
	MaxLines    = 50
	MaxQuantity = 100
)

// Item is a quantity of one product in the cart.
type Item struct {
	ProductID string
	Quantity  int
}

// Cart belongs to one customer. It holds no prices: those are looked up
// fresh whenever it's shown, and fixed only when the order is placed.
type Cart struct {
	CustomerID string
	Items      []Item
	CouponCode string
	Version    int // optimistic locking: two browser tabs can't clobber each other
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

// Empty reports whether there is nothing to check out.
func (c Cart) Empty() bool { return len(c.Items) == 0 }

// SetQuantity sets a product's quantity; 0 removes it.
func (c *Cart) SetQuantity(productID string, qty int, now time.Time) error {
	productID = strings.TrimSpace(productID)
	switch {
	case productID == "":
		return fmt.Errorf("%w: product_id is required", ErrInvalidArgument)
	case qty < 0 || qty > MaxQuantity:
		return fmt.Errorf("%w: quantity must be between 0 and %d", ErrInvalidArgument, MaxQuantity)
	}
	i := slices.IndexFunc(c.Items, func(it Item) bool { return it.ProductID == productID })
	switch {
	case qty == 0 && i >= 0:
		c.Items = slices.Delete(c.Items, i, i+1)
	case qty == 0:
		return nil
	case i >= 0:
		c.Items[i].Quantity = qty
	case len(c.Items) >= MaxLines:
		return fmt.Errorf("%w: at most %d different products", ErrInvalidArgument, MaxLines)
	default:
		c.Items = append(c.Items, Item{ProductID: productID, Quantity: qty})
	}
	c.UpdatedAt = now
	return nil
}

// SetCoupon remembers a code to apply at checkout ("" removes it). The
// order service owns coupons and validates the code when the order is placed.
func (c *Cart) SetCoupon(code string, now time.Time) error {
	code = strings.ToUpper(strings.TrimSpace(code))
	if len(code) > 32 {
		return fmt.Errorf("%w: coupon code is too long", ErrInvalidArgument)
	}
	c.CouponCode, c.UpdatedAt = code, now
	return nil
}

// Quote is a product's current name and price, for display.
type Quote struct {
	Name       string
	PriceCents int64
}

// PricedLine is an item with its current price.
type PricedLine struct {
	Item
	Name           string
	UnitPriceCents int64
	SubtotalCents  int64
}

// PricedCart is what the customer sees.
type PricedCart struct {
	Cart
	Lines         []PricedLine
	SubtotalCents int64
}

// Price combines the cart with current quotes. Products that have vanished
// from the catalogue are dropped from the view.
func Price(c Cart, quotes map[string]Quote) PricedCart {
	out := PricedCart{Cart: c, Lines: []PricedLine{}}
	for _, it := range c.Items {
		q, ok := quotes[it.ProductID]
		if !ok {
			continue
		}
		sub := int64(it.Quantity) * q.PriceCents
		out.Lines = append(out.Lines, PricedLine{Item: it, Name: q.Name, UnitPriceCents: q.PriceCents, SubtotalCents: sub})
		out.SubtotalCents += sub
	}
	return out
}

// OrderRef is what checkout returns: the order the cart became.
type OrderRef struct {
	OrderID    string
	Status     string
	TotalCents int64
}

// EventType names something the cart announces.
type EventType string

// EventExpired: a cart sat idle past its TTL and was discarded.
const EventExpired EventType = "carts.expired"

// Event is a fact the cart service publishes through its outbox.
type Event struct {
	ID         string
	Type       EventType
	Cart       Cart
	OccurredAt time.Time
}

// ExpiredEvent describes discarding c. The ID includes the cart's last
// update, so a customer's next abandoned cart gets its own event.
func ExpiredEvent(c Cart, now time.Time) Event {
	return Event{
		ID:   fmt.Sprintf("%s:%s:%d", EventExpired, c.CustomerID, c.UpdatedAt.UnixMicro()),
		Type: EventExpired, Cart: c, OccurredAt: now,
	}
}
