package domain

import (
	"errors"
	"testing"
)

func valid() Profile {
	return Profile{Name: " Alice ", Email: "alice@example.com", ShippingAddress: &Address{
		Name: "Alice", Line1: "1 Main St", City: "Berlin", PostalCode: "10115", Country: "de",
	}}
}

func TestNormalize(t *testing.T) {
	p, err := valid().Normalize()
	if err != nil {
		t.Fatal(err)
	}
	if p.Name != "Alice" || p.ShippingAddress.Country != "DE" {
		t.Fatalf("not normalised: %+v %+v", p, p.ShippingAddress)
	}

	noAddress := valid()
	noAddress.ShippingAddress = nil
	if _, err := noAddress.Normalize(); err != nil {
		t.Fatalf("address must be optional: %v", err)
	}
}

func TestNormalize_Rejects(t *testing.T) {
	tests := map[string]func(*Profile){
		"no name":           func(p *Profile) { p.Name = "  " },
		"bad email":         func(p *Profile) { p.Email = "not-an-email" },
		"display-name mail": func(p *Profile) { p.Email = "Alice <alice@example.com>" },
		"no city":           func(p *Profile) { p.ShippingAddress.City = "" },
		"3-letter country":  func(p *Profile) { p.ShippingAddress.Country = "DEU" },
		"digit country":     func(p *Profile) { p.ShippingAddress.Country = "D1" },
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			p := valid()
			mutate(&p)
			if _, err := p.Normalize(); !errors.Is(err, ErrInvalidArgument) {
				t.Fatalf("err = %v, want ErrInvalidArgument", err)
			}
		})
	}
}
