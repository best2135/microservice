package domain

import "time"

// ReservationStatus is the state of one order's hold on stock.
//
//	(none) ──orders.placed──▶ RESERVED ──orders.cancelled / payments.failed──▶ RELEASED
//	   │                  └─▶ REJECTED (nothing was held)
//	   └──cancel first──▶ CANCELLED (a tombstone: a late orders.placed is ignored)
type ReservationStatus string

const (
	ReservationReserved  ReservationStatus = "RESERVED"
	ReservationRejected  ReservationStatus = "REJECTED"
	ReservationReleased  ReservationStatus = "RELEASED"
	ReservationCancelled ReservationStatus = "CANCELLED"
)

// Rejection reasons (StockRejected.reason on the wire).
const (
	ReasonOutOfStock     = "out_of_stock"
	ReasonUnknownProduct = "unknown_product"
)

// Reservation is inventory's record of one order. Its existence is what makes
// every handler idempotent: whatever happened to an order, happened once.
type Reservation struct {
	OrderID   string
	Lines     []StockLine
	Status    ReservationStatus
	Reason    string // for REJECTED
	ProductID string // for REJECTED: the first line that failed
	UpdatedAt time.Time
}

// EventType names something inventory announces.
type EventType string

const (
	EventStockReserved EventType = "inventory.stock_reserved"
	EventStockRejected EventType = "inventory.stock_rejected"
	EventLowStock      EventType = "inventory.low_stock"
)

// Event is a fact inventory publishes through its outbox.
type Event struct {
	ID         string // deterministic, so re-recording it is a no-op
	Type       EventType
	OrderID    string
	Reason     string  // stock_rejected
	ProductID  string  // stock_rejected, low_stock
	Product    Product // low_stock: the product after the change
	OccurredAt time.Time
}

// Reserve decides what to do with orders.placed for orderID, given its
// existing reservation (nil if none) and the products its lines name. It
// mutates products only if it reserves everything.
//
//   - Any existing record means the order was handled already (reserved,
//     rejected, or cancelled before we got here): do nothing.
//   - All lines fit: take the stock, RESERVED, plus low-stock alerts for
//     products that just crossed their threshold.
//   - Any line doesn't fit: take nothing, REJECTED with the reason.
func Reserve(existing *Reservation, orderID string, lines []StockLine, products map[string]*Product, now time.Time) (*Reservation, []Event, error) {
	if existing != nil {
		return nil, nil, nil
	}
	if err := ValidateLines(lines); err != nil {
		return nil, nil, err
	}
	reject := func(reason, productID string) (*Reservation, []Event, error) {
		r := &Reservation{OrderID: orderID, Lines: lines, Status: ReservationRejected, Reason: reason, ProductID: productID, UpdatedAt: now}
		return r, []Event{{
			ID: string(EventStockRejected) + ":" + orderID, Type: EventStockRejected,
			OrderID: orderID, Reason: reason, ProductID: productID, OccurredAt: now,
		}}, nil
	}

	need := map[string]int{}
	for _, l := range lines {
		need[l.ProductID] += l.Quantity
	}
	for _, l := range lines { // in line order, so the reported product is deterministic
		p, ok := products[l.ProductID]
		switch {
		case !ok:
			return reject(ReasonUnknownProduct, l.ProductID)
		case p.Stock < need[l.ProductID]:
			return reject(ReasonOutOfStock, l.ProductID)
		}
	}

	evs := []Event{{ID: string(EventStockReserved) + ":" + orderID, Type: EventStockReserved, OrderID: orderID, OccurredAt: now}}
	for _, l := range lines {
		p := products[l.ProductID]
		wasLow := p.Low()
		if err := p.Reserve(l.Quantity); err != nil {
			return nil, nil, err // can't happen: checked above
		}
		if !wasLow && p.Low() {
			evs = append(evs, Event{
				ID: string(EventLowStock) + ":" + p.ID + ":" + orderID, Type: EventLowStock,
				ProductID: p.ID, Product: *p, OrderID: orderID, OccurredAt: now,
			})
		}
	}
	return &Reservation{OrderID: orderID, Lines: lines, Status: ReservationReserved, UpdatedAt: now}, evs, nil
}

// Release decides what to do when orderID is cancelled or its payment failed.
//
//   - RESERVED: give the stock back, RELEASED.
//   - No record yet: the cancel overtook orders.placed. Leave a CANCELLED
//     tombstone so the late arrival reserves nothing.
//   - Anything else (rejected, released, tombstoned): nothing to do.
func Release(existing *Reservation, orderID string, products map[string]*Product, now time.Time) (*Reservation, error) {
	if existing == nil {
		return &Reservation{OrderID: orderID, Status: ReservationCancelled, UpdatedAt: now}, nil
	}
	if existing.Status != ReservationReserved {
		return nil, nil
	}
	for _, l := range existing.Lines {
		p, ok := products[l.ProductID]
		if !ok {
			continue // product deleted since: nothing to put back
		}
		if err := p.Release(l.Quantity); err != nil {
			return nil, err
		}
	}
	r := *existing
	r.Status, r.UpdatedAt = ReservationReleased, now
	return &r, nil
}
