package domain

import (
	"testing"
	"time"
)

var t0 = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

const step = 10 * time.Second

func TestLifecycle(t *testing.T) {
	s, err := NewPending("o1", "alice", Address{Line1: "1 Main St", Country: "DE"}, t0)
	if err != nil {
		t.Fatal(err)
	}
	if _, moved := s.Advance(t0.Add(time.Hour), step, "T1"); moved {
		t.Fatal("unpaid parcel moved")
	}
	if !s.Activate(t0, step) || s.Status != StatusPacking || s.Activate(t0, step) {
		t.Fatalf("activate: %+v (second activate must be a no-op)", s)
	}
	if _, moved := s.Advance(t0.Add(step-time.Second), step, "T1"); moved {
		t.Fatal("moved before it was due")
	}
	ev, moved := s.Advance(t0.Add(step), step, "T1")
	if !moved || ev != EventShipped || s.Status != StatusShipped || s.TrackingNumber != "T1" || s.Carrier != Carrier {
		t.Fatalf("ship: %v %v %+v", ev, moved, s)
	}
	if s.Cancel(t0.Add(step)) {
		t.Fatal("cancelled a parcel that already left")
	}
	ev, moved = s.Advance(t0.Add(2*step), step, "T2")
	if !moved || ev != EventDelivered || s.Status != StatusDelivered || s.TrackingNumber != "T1" {
		t.Fatalf("deliver: %v %v %+v", ev, moved, s)
	}
	if _, moved := s.Advance(t0.Add(time.Hour), step, "T3"); moved {
		t.Fatal("delivered parcel moved again")
	}
}

func TestCancel(t *testing.T) {
	for _, st := range []Status{StatusAwaitingPayment, StatusPacking} {
		s := Shipment{Status: st, NextStepAt: t0}
		if !s.Cancel(t0) || s.Status != StatusCancelled || !s.NextStepAt.IsZero() {
			t.Errorf("%s: %+v", st, s)
		}
	}
	for _, st := range []Status{StatusShipped, StatusDelivered, StatusCancelled} {
		s := Shipment{Status: st}
		if s.Cancel(t0) || s.Status != st {
			t.Errorf("%s changed: %+v", st, s)
		}
	}
	c := Tombstone("o1", t0)
	if c.Activate(t0, step) {
		t.Fatal("tombstone activated")
	}
}
