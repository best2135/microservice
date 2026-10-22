// Package domain holds the customer model. Standard library only.
package domain

import (
	"errors"
	"fmt"
	"net/mail"
	"strings"
	"time"
	"unicode/utf8"
)

var (
	ErrNotFound        = errors.New("customer not found")
	ErrInvalidArgument = errors.New("invalid argument")
	ErrForbidden       = errors.New("forbidden")
)

// Address is a postal address.
type Address struct {
	Name       string
	Line1      string
	Line2      string
	City       string
	PostalCode string
	Country    string // ISO 3166-1 alpha-2, upper case
}

// Customer is a profile. ID is the identity provider's subject: the same
// value as the token's "sub", so every service agrees on who someone is.
type Customer struct {
	ID              string
	Name            string
	Email           string
	ShippingAddress *Address // nil until the customer adds one
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

// Profile is what a customer may change about themselves.
type Profile struct {
	Name            string
	Email           string
	ShippingAddress *Address
}

const maxField = 200

// Normalize trims every field, upper-cases the country and validates.
func (p Profile) Normalize() (Profile, error) {
	p.Name, p.Email = strings.TrimSpace(p.Name), strings.TrimSpace(p.Email)
	switch {
	case p.Name == "":
		return Profile{}, fmt.Errorf("%w: name is required", ErrInvalidArgument)
	case utf8.RuneCountInString(p.Name) > maxField:
		return Profile{}, fmt.Errorf("%w: name is too long", ErrInvalidArgument)
	}
	if addr, err := mail.ParseAddress(p.Email); err != nil || addr.Address != p.Email {
		return Profile{}, fmt.Errorf("%w: email must be a plain address like name@example.com", ErrInvalidArgument)
	}
	if p.ShippingAddress != nil {
		a, err := p.ShippingAddress.normalize()
		if err != nil {
			return Profile{}, err
		}
		p.ShippingAddress = &a
	}
	return p, nil
}

func (a Address) normalize() (Address, error) {
	for _, f := range []*string{&a.Name, &a.Line1, &a.Line2, &a.City, &a.PostalCode, &a.Country} {
		*f = strings.TrimSpace(*f)
		if utf8.RuneCountInString(*f) > maxField {
			return Address{}, fmt.Errorf("%w: address field is too long", ErrInvalidArgument)
		}
	}
	a.Country = strings.ToUpper(a.Country)
	switch {
	case a.Name == "", a.Line1 == "", a.City == "", a.PostalCode == "":
		return Address{}, fmt.Errorf("%w: address needs name, line1, city and postal_code", ErrInvalidArgument)
	case len(a.Country) != 2 || a.Country[0] < 'A' || a.Country[0] > 'Z' || a.Country[1] < 'A' || a.Country[1] > 'Z':
		return Address{}, fmt.Errorf("%w: country must be a two-letter code such as DE or US", ErrInvalidArgument)
	}
	return a, nil
}

// Actor is the authenticated caller.
type Actor struct {
	ID    string
	Admin bool
}
