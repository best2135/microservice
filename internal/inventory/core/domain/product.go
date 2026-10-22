// Package domain holds the inventory business model. It imports nothing but
// the standard library: no gRPC, no HTTP, no database.
package domain

import (
	"errors"
	"fmt"
	"strings"
)

// Sentinel errors. Adapters translate these to transport status codes.
var (
	ErrNotFound          = errors.New("product not found")
	ErrAlreadyExists     = errors.New("product already exists")
	ErrInvalidArgument   = errors.New("invalid argument")
	ErrInsufficientStock = errors.New("insufficient stock")
)

// DefaultLowStockThreshold applies when a product doesn't set its own.
const DefaultLowStockThreshold = 5

// Product is a sellable item and its on-hand stock.
type Product struct {
	ID         string
	Name       string
	PriceCents int64
	Stock      int
	// LowStockThreshold: falling below it raises a low-stock alert. 0
	// disables alerts for the product.
	LowStockThreshold int
}

// NewProduct validates and constructs a Product.
func NewProduct(id, name string, priceCents int64, stock, lowStockThreshold int) (Product, error) {
	name = strings.TrimSpace(name)
	switch {
	case id == "":
		return Product{}, fmt.Errorf("%w: id is required", ErrInvalidArgument)
	case name == "":
		return Product{}, fmt.Errorf("%w: name is required", ErrInvalidArgument)
	case priceCents <= 0:
		return Product{}, fmt.Errorf("%w: price_cents must be positive", ErrInvalidArgument)
	case stock < 0:
		return Product{}, fmt.Errorf("%w: stock must not be negative", ErrInvalidArgument)
	case lowStockThreshold < 0:
		return Product{}, fmt.Errorf("%w: low_stock_threshold must not be negative", ErrInvalidArgument)
	}
	return Product{ID: id, Name: name, PriceCents: priceCents, Stock: stock, LowStockThreshold: lowStockThreshold}, nil
}

// Reserve takes qty units out of stock.
func (p *Product) Reserve(qty int) error {
	if qty <= 0 {
		return fmt.Errorf("%w: quantity must be positive", ErrInvalidArgument)
	}
	if qty > p.Stock {
		return fmt.Errorf("%w: product %s has %d, requested %d", ErrInsufficientStock, p.ID, p.Stock, qty)
	}
	p.Stock -= qty
	return nil
}

// Low reports whether stock is below the product's alert threshold.
func (p Product) Low() bool { return p.Stock < p.LowStockThreshold }

// Release puts qty units back into stock.
func (p *Product) Release(qty int) error {
	if qty <= 0 {
		return fmt.Errorf("%w: quantity must be positive", ErrInvalidArgument)
	}
	p.Stock += qty
	return nil
}

// StockLine is a quantity of one product, used for reservations.
type StockLine struct {
	ProductID string
	Quantity  int
}

// ValidateLines checks a reservation request before touching storage.
func ValidateLines(lines []StockLine) error {
	if len(lines) == 0 {
		return fmt.Errorf("%w: at least one line is required", ErrInvalidArgument)
	}
	for i, l := range lines {
		if l.ProductID == "" {
			return fmt.Errorf("%w: lines[%d].product_id is required", ErrInvalidArgument, i)
		}
		if l.Quantity <= 0 {
			return fmt.Errorf("%w: lines[%d].quantity must be positive", ErrInvalidArgument, i)
		}
	}
	return nil
}

// ProductIDs returns the distinct product IDs referenced by lines.
func ProductIDs(lines []StockLine) []string {
	seen := make(map[string]bool, len(lines))
	ids := make([]string, 0, len(lines))
	for _, l := range lines {
		if !seen[l.ProductID] {
			seen[l.ProductID] = true
			ids = append(ids, l.ProductID)
		}
	}
	return ids
}
