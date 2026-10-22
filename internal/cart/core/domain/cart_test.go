package domain

import (
	"errors"
	"testing"
	"time"
)

var t0 = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func TestSetQuantity(t *testing.T) {
	var c Cart
	_ = c.SetQuantity("kb", 2, t0)
	_ = c.SetQuantity("mouse", 1, t0)
	_ = c.SetQuantity("kb", 5, t0) // update in place
	if len(c.Items) != 2 || c.Items[0] != (Item{"kb", 5}) || !c.UpdatedAt.Equal(t0) {
		t.Fatalf("cart = %+v", c)
	}
	_ = c.SetQuantity("kb", 0, t0) // remove
	if len(c.Items) != 1 || c.Items[0].ProductID != "mouse" {
		t.Fatalf("after remove = %+v", c.Items)
	}
	for _, bad := range []struct {
		id  string
		qty int
	}{{"", 1}, {"kb", -1}, {"kb", MaxQuantity + 1}} {
		if err := c.SetQuantity(bad.id, bad.qty, t0); !errors.Is(err, ErrInvalidArgument) {
			t.Errorf("%+v: err = %v", bad, err)
		}
	}
	var full Cart
	for i := range MaxLines {
		_ = full.SetQuantity(string(rune('A'+i%26))+string(rune('a'+i/26)), 1, t0)
	}
	if err := full.SetQuantity("one-more", 1, t0); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("over MaxLines err = %v", err)
	}
}

func TestPrice(t *testing.T) {
	c := Cart{Items: []Item{{"kb", 2}, {"gone", 1}, {"mouse", 1}}}
	p := Price(c, map[string]Quote{"kb": {Name: "Keyboard", PriceCents: 1000}, "mouse": {Name: "Mouse", PriceCents: 250}})
	if len(p.Lines) != 2 || p.SubtotalCents != 2250 || p.Lines[0].SubtotalCents != 2000 {
		t.Fatalf("priced = %+v", p)
	}
}

func TestExpiredEventIDs(t *testing.T) {
	a := ExpiredEvent(Cart{CustomerID: "alice", UpdatedAt: t0}, t0)
	b := ExpiredEvent(Cart{CustomerID: "alice", UpdatedAt: t0.Add(time.Hour)}, t0)
	if a.ID == b.ID || a.ID != ExpiredEvent(Cart{CustomerID: "alice", UpdatedAt: t0}, t0.Add(time.Minute)).ID {
		t.Fatalf("ids: %s %s", a.ID, b.ID)
	}
}
