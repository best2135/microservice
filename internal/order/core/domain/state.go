package domain

import (
	"fmt"
	"time"
)

// Status is the lifecycle state of an order.
//
//	PENDING ──stock reserved──▶ AWAITING_PAYMENT ──paid──▶ CONFIRMED ──▶ SHIPPED ──▶ DELIVERED
//	   │                              │                       │
//	   ├─ stock rejected ─▶ FAILED ◀──┴─ payment failed       │
//	   └──────────── Cancel() ────────┴───────────────────────┴─▶ CANCELLED
type Status string

const (
	StatusPending         Status = "PENDING"
	StatusAwaitingPayment Status = "AWAITING_PAYMENT"
	StatusConfirmed       Status = "CONFIRMED"
	StatusShipped         Status = "SHIPPED"
	StatusDelivered       Status = "DELIVERED"
	StatusCancelled       Status = "CANCELLED"
	StatusFailed          Status = "FAILED"
)

// Statuses lists every status, for exhaustive tests and validation.
var Statuses = []Status{StatusPending, StatusAwaitingPayment, StatusConfirmed, StatusShipped, StatusDelivered, StatusCancelled, StatusFailed}

// progress orders the happy path. The saga only ever moves forward.
var progress = map[Status]int{
	StatusPending: 0, StatusAwaitingPayment: 1, StatusConfirmed: 2, StatusShipped: 3, StatusDelivered: 4,
}

// Terminal reports whether nothing can change the order any more.
func (s Status) Terminal() bool {
	return s == StatusDelivered || s == StatusCancelled || s == StatusFailed
}

// Failure reasons (OrderFailed.reason on the wire).
const (
	ReasonOutOfStock      = "out_of_stock"
	ReasonUnknownProduct  = "unknown_product"
	ReasonPaymentDeclined = "payment_declined"
)

// SagaEventKind is something another service reported about an order.
type SagaEventKind string

const (
	StockReserved    SagaEventKind = "stock_reserved"    // inventory
	StockRejected    SagaEventKind = "stock_rejected"    // inventory
	PaymentSucceeded SagaEventKind = "payment_succeeded" // payment
	PaymentFailed    SagaEventKind = "payment_failed"    // payment
	Shipped          SagaEventKind = "shipped"           // shipping
	Delivered        SagaEventKind = "delivered"         // shipping
)

// SagaEventKinds lists every kind, for exhaustive tests.
var SagaEventKinds = []SagaEventKind{StockReserved, StockRejected, PaymentSucceeded, PaymentFailed, Shipped, Delivered}

// SagaEvent is a participant's report, translated into order terms.
type SagaEvent struct {
	Kind   SagaEventKind
	Reason string // for the failure kinds
}

// Outcome says what applying a SagaEvent did.
type Outcome string

const (
	// Applied: the order moved to a new status.
	Applied Outcome = "applied"
	// Stale: the event is old news (a duplicate, or overtaken by a later
	// one, or the order already ended). Normal with at-least-once,
	// unordered delivery; nothing to do.
	Stale Outcome = "stale"
	// Conflict: the event contradicts the order, e.g. a parcel shipped for an
	// order that was already cancelled. Nothing changes, but a human should
	// look: it's counted and logged.
	Conflict Outcome = "conflict"
)

var progressTarget = map[SagaEventKind]Status{
	StockReserved:    StatusAwaitingPayment,
	PaymentSucceeded: StatusConfirmed,
	Shipped:          StatusShipped,
	Delivered:        StatusDelivered,
}

// Apply moves the order forward in response to e. The rules:
//
//   - Progress events move to their target status only if that is further
//     along than the current one. Events can arrive late or twice, so a
//     backwards or repeated move is Stale, not an error. Because every
//     status after PENDING implies the earlier steps happened, skipping
//     ahead (payment succeeded before we heard stock was reserved) is fine.
//   - Failure events fail the order only before it's confirmed.
//   - Once terminal, nothing changes. A parcel moving for a cancelled or
//     failed order is a Conflict; anything else is Stale.
func (o *Order) Apply(e SagaEvent, at time.Time) Outcome {
	if target, ok := progressTarget[e.Kind]; ok {
		switch {
		case o.Status == StatusCancelled || o.Status == StatusFailed:
			if e.Kind == Shipped || e.Kind == Delivered {
				return Conflict
			}
			return Stale
		case progress[target] <= progress[o.Status]:
			return Stale
		}
		o.Status, o.UpdatedAt = target, at
		return Applied
	}

	// StockRejected, PaymentFailed.
	if o.Status != StatusPending && o.Status != StatusAwaitingPayment {
		return Stale
	}
	o.Status, o.FailureReason, o.UpdatedAt = StatusFailed, e.Reason, at
	return Applied
}

// Cancellable reports whether the customer may still cancel: until the
// parcel has left.
func (s Status) Cancellable() bool {
	return s == StatusPending || s == StatusAwaitingPayment || s == StatusConfirmed
}

// Cancel moves the order to CANCELLED and returns the status it left, which
// tells participants what to undo (a CONFIRMED order has been paid for).
func (o *Order) Cancel(now time.Time) (Status, error) {
	prev := o.Status
	if !prev.Cancellable() {
		return prev, fmt.Errorf("%w: cannot cancel an order that is %s", ErrInvalidState, prev)
	}
	o.Status, o.UpdatedAt = StatusCancelled, now
	return prev, nil
}

// ReleasesCoupon reports whether moving from prev to the order's current
// status ends it unsuccessfully, so its coupon redemption is given back.
func (o Order) ReleasesCoupon(prev Status) bool {
	return o.Discount.CouponCode != "" && !prev.Terminal() &&
		(o.Status == StatusCancelled || o.Status == StatusFailed)
}
