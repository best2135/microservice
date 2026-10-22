package domain

import (
	"errors"
	"testing"
	"time"
)

// TestApply_EveryStatusAndEvent pins down the whole state machine: every
// status crossed with every event, so no combination is left to chance.
func TestApply_EveryStatusAndEvent(t *testing.T) {
	type result struct {
		outcome Outcome
		status  Status
	}
	applied := func(s Status) result { return result{Applied, s} }
	stale := func(s Status) result { return result{Stale, s} }
	conflict := func(s Status) result { return result{Conflict, s} }

	want := map[Status]map[SagaEventKind]result{
		StatusPending: {
			StockReserved:    applied(StatusAwaitingPayment),
			StockRejected:    applied(StatusFailed),
			PaymentSucceeded: applied(StatusConfirmed), // stock_reserved still in flight: skip ahead
			PaymentFailed:    applied(StatusFailed),
			Shipped:          applied(StatusShipped),
			Delivered:        applied(StatusDelivered),
		},
		StatusAwaitingPayment: {
			StockReserved:    stale(StatusAwaitingPayment), // duplicate
			StockRejected:    applied(StatusFailed),
			PaymentSucceeded: applied(StatusConfirmed),
			PaymentFailed:    applied(StatusFailed),
			Shipped:          applied(StatusShipped),
			Delivered:        applied(StatusDelivered),
		},
		StatusConfirmed: {
			StockReserved:    stale(StatusConfirmed), // arrived late
			StockRejected:    stale(StatusConfirmed),
			PaymentSucceeded: stale(StatusConfirmed),
			PaymentFailed:    stale(StatusConfirmed),
			Shipped:          applied(StatusShipped),
			Delivered:        applied(StatusDelivered),
		},
		StatusShipped: {
			StockReserved:    stale(StatusShipped),
			StockRejected:    stale(StatusShipped),
			PaymentSucceeded: stale(StatusShipped),
			PaymentFailed:    stale(StatusShipped),
			Shipped:          stale(StatusShipped),
			Delivered:        applied(StatusDelivered),
		},
		StatusDelivered: {
			StockReserved: stale(StatusDelivered), StockRejected: stale(StatusDelivered),
			PaymentSucceeded: stale(StatusDelivered), PaymentFailed: stale(StatusDelivered),
			Shipped: stale(StatusDelivered), Delivered: stale(StatusDelivered),
		},
		StatusCancelled: {
			StockReserved:    stale(StatusCancelled), // inventory releases it on orders.cancelled
			StockRejected:    stale(StatusCancelled),
			PaymentSucceeded: stale(StatusCancelled), // payment refunds it on orders.cancelled
			PaymentFailed:    stale(StatusCancelled),
			Shipped:          conflict(StatusCancelled), // lost the race: a human must look
			Delivered:        conflict(StatusCancelled),
		},
		StatusFailed: {
			StockReserved: stale(StatusFailed), StockRejected: stale(StatusFailed),
			PaymentSucceeded: stale(StatusFailed), PaymentFailed: stale(StatusFailed),
			Shipped: conflict(StatusFailed), Delivered: conflict(StatusFailed),
		},
	}

	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, from := range Statuses {
		for _, kind := range SagaEventKinds {
			exp, ok := want[from][kind]
			if !ok {
				t.Fatalf("table is missing %s × %s", from, kind)
			}
			t.Run(string(from)+"/"+string(kind), func(t *testing.T) {
				o := Order{Status: from}
				got := o.Apply(SagaEvent{Kind: kind, Reason: "why"}, at)
				if got != exp.outcome || o.Status != exp.status {
					t.Fatalf("got %s → %s, want %s → %s", got, o.Status, exp.outcome, exp.status)
				}
				if got == Applied && !o.UpdatedAt.Equal(at) {
					t.Error("UpdatedAt not set")
				}
				if got != Applied && !o.UpdatedAt.IsZero() {
					t.Error("a non-applied event changed the order")
				}
				if o.Status == StatusFailed && got == Applied && o.FailureReason != "why" {
					t.Errorf("failure reason = %q", o.FailureReason)
				}
			})
		}
	}
}

func TestCancel_EveryStatus(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, from := range Statuses {
		t.Run(string(from), func(t *testing.T) {
			o := Order{Status: from}
			prev, err := o.Cancel(now)
			if prev != from {
				t.Errorf("previous status = %s", prev)
			}
			if from.Cancellable() {
				if err != nil || o.Status != StatusCancelled {
					t.Fatalf("cancel from %s: %v, status %s", from, err, o.Status)
				}
				return
			}
			if !errors.Is(err, ErrInvalidState) || o.Status != from {
				t.Fatalf("cancel from %s: err %v, status %s; want ErrInvalidState and unchanged", from, err, o.Status)
			}
		})
	}
	for _, s := range []Status{StatusPending, StatusAwaitingPayment, StatusConfirmed} {
		if !s.Cancellable() {
			t.Errorf("%s must be cancellable", s)
		}
	}
}

func TestReleasesCoupon(t *testing.T) {
	withCoupon := Order{Discount: Discount{CouponCode: "SAVE10", Cents: 100}}
	tests := []struct {
		prev, now Status
		coupon    bool
		want      bool
	}{
		{StatusPending, StatusFailed, true, true},
		{StatusConfirmed, StatusCancelled, true, true},
		{StatusPending, StatusAwaitingPayment, true, false},
		{StatusCancelled, StatusCancelled, true, false}, // already given back
		{StatusPending, StatusFailed, false, false},     // nothing to give back
	}
	for _, tt := range tests {
		o := withCoupon
		if !tt.coupon {
			o.Discount = Discount{}
		}
		o.Status = tt.now
		if got := o.ReleasesCoupon(tt.prev); got != tt.want {
			t.Errorf("%s → %s (coupon %v) = %v, want %v", tt.prev, tt.now, tt.coupon, got, tt.want)
		}
	}
}

func TestEventForStatus(t *testing.T) {
	for _, s := range Statuses {
		typ, ok := EventForStatus(s)
		switch s {
		case StatusConfirmed, StatusFailed, StatusCancelled:
			if !ok || typ == "" {
				t.Errorf("%s publishes nothing", s)
			}
		default:
			if ok {
				t.Errorf("%s publishes %s; the participant already announced it", s, typ)
			}
		}
	}
}
