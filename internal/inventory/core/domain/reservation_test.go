package domain

import (
	"testing"
	"time"
)

var at = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func stock(ps ...Product) map[string]*Product {
	m := map[string]*Product{}
	for _, p := range ps {
		m[p.ID] = &p
	}
	return m
}

func TestReserve(t *testing.T) {
	lines := []StockLine{{"kb", 2}, {"mouse", 1}}

	t.Run("all lines fit", func(t *testing.T) {
		ps := stock(Product{ID: "kb", Stock: 5}, Product{ID: "mouse", Stock: 1})
		r, evs, err := Reserve(nil, "o1", lines, ps, at)
		if err != nil || r.Status != ReservationReserved || ps["kb"].Stock != 3 || ps["mouse"].Stock != 0 {
			t.Fatalf("got %+v, %v; stock kb=%d mouse=%d", r, err, ps["kb"].Stock, ps["mouse"].Stock)
		}
		if len(evs) != 1 || evs[0].Type != EventStockReserved || evs[0].ID != "inventory.stock_reserved:o1" {
			t.Fatalf("events = %+v", evs)
		}
	})

	for name, tt := range map[string]struct {
		ps      map[string]*Product
		reason  string
		product string
	}{
		"one line short":  {stock(Product{ID: "kb", Stock: 5}, Product{ID: "mouse", Stock: 0}), ReasonOutOfStock, "mouse"},
		"unknown product": {stock(Product{ID: "kb", Stock: 5}), ReasonUnknownProduct, "mouse"},
	} {
		t.Run(name+": nothing is taken", func(t *testing.T) {
			r, evs, err := Reserve(nil, "o1", lines, tt.ps, at)
			if err != nil || r.Status != ReservationRejected || r.Reason != tt.reason || r.ProductID != tt.product {
				t.Fatalf("got %+v, %v", r, err)
			}
			if tt.ps["kb"].Stock != 5 {
				t.Fatalf("kb stock = %d: a rejected order took stock", tt.ps["kb"].Stock)
			}
			if len(evs) != 1 || evs[0].Type != EventStockRejected || evs[0].Reason != tt.reason {
				t.Fatalf("events = %+v", evs)
			}
		})
	}

	t.Run("already handled: do nothing", func(t *testing.T) {
		for _, st := range []ReservationStatus{ReservationReserved, ReservationRejected, ReservationReleased, ReservationCancelled} {
			ps := stock(Product{ID: "kb", Stock: 5}, Product{ID: "mouse", Stock: 5})
			r, evs, err := Reserve(&Reservation{OrderID: "o1", Status: st}, "o1", lines, ps, at)
			if r != nil || evs != nil || err != nil || ps["kb"].Stock != 5 {
				t.Errorf("%s: got %+v %+v %v", st, r, evs, err)
			}
		}
	})

	t.Run("low stock alert fires once, on crossing", func(t *testing.T) {
		ps := stock(Product{ID: "kb", Name: "Keyboard", Stock: 6, LowStockThreshold: 5})
		_, evs, _ := Reserve(nil, "o1", []StockLine{{"kb", 2}}, ps, at) // 6 → 4: crosses
		if len(evs) != 2 || evs[1].Type != EventLowStock || evs[1].Product.Stock != 4 {
			t.Fatalf("events = %+v, want reserved + low_stock", evs)
		}
		_, evs, _ = Reserve(nil, "o2", []StockLine{{"kb", 1}}, ps, at) // 4 → 3: already low
		if len(evs) != 1 {
			t.Fatalf("second order raised another alert: %+v", evs)
		}
		ps = stock(Product{ID: "kb", Stock: 6, LowStockThreshold: 0}) // alerts off
		if _, evs, _ = Reserve(nil, "o3", []StockLine{{"kb", 6}}, ps, at); len(evs) != 1 {
			t.Fatalf("threshold 0 still alerted: %+v", evs)
		}
	})
}

func TestRelease(t *testing.T) {
	held := &Reservation{OrderID: "o1", Status: ReservationReserved, Lines: []StockLine{{"kb", 2}}}

	ps := stock(Product{ID: "kb", Stock: 3})
	r, err := Release(held, "o1", ps, at)
	if err != nil || r.Status != ReservationReleased || ps["kb"].Stock != 5 {
		t.Fatalf("got %+v, %v, stock %d", r, err, ps["kb"].Stock)
	}

	r, _ = Release(nil, "o1", stock(), at)
	if r == nil || r.Status != ReservationCancelled {
		t.Fatalf("no reservation yet: got %+v, want a CANCELLED tombstone", r)
	}

	for _, st := range []ReservationStatus{ReservationRejected, ReservationReleased, ReservationCancelled} {
		ps := stock(Product{ID: "kb", Stock: 3})
		if r, _ := Release(&Reservation{Status: st, Lines: held.Lines}, "o1", ps, at); r != nil || ps["kb"].Stock != 3 {
			t.Errorf("%s: released again: %+v, stock %d", st, r, ps["kb"].Stock)
		}
	}
}
