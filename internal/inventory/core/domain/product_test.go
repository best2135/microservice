package domain

import (
	"errors"
	"slices"
	"testing"
)

func TestNewProduct(t *testing.T) {
	tests := []struct {
		name    string
		id      string
		pName   string
		price   int64
		stock   int
		wantErr error
	}{
		{"valid", "p1", "Keyboard", 4999, 10, nil},
		{"zero stock ok", "p1", "Keyboard", 4999, 0, nil},
		{"missing id", "", "Keyboard", 4999, 10, ErrInvalidArgument},
		{"blank name", "p1", "   ", 4999, 10, ErrInvalidArgument},
		{"zero price", "p1", "Keyboard", 0, 10, ErrInvalidArgument},
		{"negative stock", "p1", "Keyboard", 4999, -1, ErrInvalidArgument},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, err := NewProduct(tt.id, tt.pName, tt.price, tt.stock, DefaultLowStockThreshold)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
			if err == nil && (p.ID != tt.id || p.Stock != tt.stock) {
				t.Errorf("product = %+v", p)
			}
		})
	}
}

func TestProduct_ReserveRelease(t *testing.T) {
	p := Product{ID: "p1", Stock: 5}

	if err := p.Reserve(3); err != nil {
		t.Fatalf("Reserve(3): %v", err)
	}
	if p.Stock != 2 {
		t.Fatalf("stock = %d, want 2", p.Stock)
	}
	if err := p.Reserve(3); !errors.Is(err, ErrInsufficientStock) {
		t.Fatalf("Reserve(3) err = %v, want ErrInsufficientStock", err)
	}
	if p.Stock != 2 {
		t.Fatalf("failed reserve changed stock to %d", p.Stock)
	}
	if err := p.Reserve(0); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("Reserve(0) err = %v", err)
	}
	if err := p.Release(4); err != nil || p.Stock != 6 {
		t.Fatalf("Release(4) = %v, stock %d", err, p.Stock)
	}
	if err := p.Release(-1); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("Release(-1) err = %v", err)
	}
}

func TestValidateLines(t *testing.T) {
	tests := []struct {
		name  string
		lines []StockLine
		ok    bool
	}{
		{"ok", []StockLine{{"p1", 1}}, true},
		{"empty", nil, false},
		{"missing id", []StockLine{{"", 1}}, false},
		{"zero qty", []StockLine{{"p1", 0}}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateLines(tt.lines)
			if (err == nil) != tt.ok {
				t.Fatalf("err = %v, ok = %v", err, tt.ok)
			}
			if err != nil && !errors.Is(err, ErrInvalidArgument) {
				t.Fatalf("err %v does not wrap ErrInvalidArgument", err)
			}
		})
	}
}

func TestProductIDs_Dedupes(t *testing.T) {
	got := ProductIDs([]StockLine{{"a", 1}, {"b", 1}, {"a", 2}})
	if !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("ProductIDs = %v", got)
	}
}
