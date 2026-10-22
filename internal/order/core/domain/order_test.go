package domain

import (
	"errors"
	"strings"
	"testing"
	"time"
)

var now = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

func TestValidateRequest(t *testing.T) {
	many := make([]Line, MaxLines+1)
	for i := range many {
		many[i] = Line{ProductID: string(rune('a' + i)), Quantity: 1}
	}
	tests := []struct {
		name     string
		customer string
		lines    []Line
		wantErr  string
	}{
		{"valid", "c1", []Line{{"p1", 1}, {"p2", MaxQuantity}}, ""},
		{"missing customer", "  ", []Line{{"p1", 1}}, "customer_id is required"},
		{"long customer", strings.Repeat("x", 65), []Line{{"p1", 1}}, "at most 64"},
		{"no items", "c1", nil, "at least one item"},
		{"too many items", "c1", many, "at most 50 items"},
		{"missing product", "c1", []Line{{"", 1}}, "items[0].product_id"},
		{"zero qty", "c1", []Line{{"p1", 0}}, "items[0].quantity"},
		{"too large qty", "c1", []Line{{"p1", MaxQuantity + 1}}, "items[0].quantity"},
		{"duplicate product", "c1", []Line{{"p1", 1}, {"p1", 2}}, "more than once"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateRequest(tt.customer, tt.lines)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if !errors.Is(err, ErrInvalidArgument) || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want ErrInvalidArgument containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestNewOrder(t *testing.T) {
	items := []Item{
		{ProductID: "p1", Name: "Keyboard", Quantity: 2, UnitPriceCents: 1000},
		{ProductID: "p2", Name: "Mouse", Quantity: 1, UnitPriceCents: 250},
	}
	o, err := NewOrder("o1", " c1 ", items, now)
	if err != nil {
		t.Fatalf("NewOrder: %v", err)
	}
	if o.CustomerID != "c1" || !o.CreatedAt.Equal(now) {
		t.Errorf("order = %+v", o)
	}
	if got := o.TotalCents(); got != 2250 {
		t.Errorf("TotalCents = %d, want 2250", got)
	}
	if o.Status != StatusPending {
		t.Errorf("new order status = %s, want PENDING (the saga starts)", o.Status)
	}
	if lines := o.Lines(); len(lines) != 2 || lines[0] != (Line{"p1", 2}) {
		t.Errorf("Lines = %v", lines)
	}

	if _, err := NewOrder("o1", "c1", []Item{{ProductID: "p1", Quantity: 1}}, now); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("zero price err = %v", err)
	}
	if _, err := NewOrder("", "c1", items, now); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("missing id err = %v", err)
	}
}
