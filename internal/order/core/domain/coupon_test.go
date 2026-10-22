package domain

import (
	"errors"
	"testing"
	"time"
)

var t0 = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

func validCoupon() CouponInput {
	return CouponInput{Code: " save10 ", PercentOff: 10, ExpiresAt: t0.Add(24 * time.Hour), MaxRedemptions: 5}
}

func TestNewCoupon(t *testing.T) {
	c, err := NewCoupon(validCoupon(), t0)
	if err != nil || c.Code != "SAVE10" {
		t.Fatalf("NewCoupon = %+v, %v", c, err)
	}
	bad := map[string]func(*CouponInput){
		"short code":      func(c *CouponInput) { c.Code = "AB" },
		"symbols":         func(c *CouponInput) { c.Code = "SAVE 10!" },
		"both discounts":  func(c *CouponInput) { c.AmountOffCents = 500 },
		"no discount":     func(c *CouponInput) { c.PercentOff = 0 },
		"over 100%":       func(c *CouponInput) { c.PercentOff = 101 },
		"no redemptions":  func(c *CouponInput) { c.MaxRedemptions = 0 },
		"already expired": func(c *CouponInput) { c.ExpiresAt = t0 },
	}
	for name, mutate := range bad {
		t.Run(name, func(t *testing.T) {
			in := validCoupon()
			mutate(&in)
			if _, err := NewCoupon(in, t0); !errors.Is(err, ErrInvalidArgument) {
				t.Fatalf("err = %v, want ErrInvalidArgument", err)
			}
		})
	}
}

func TestDiscountFor(t *testing.T) {
	pct := Coupon{Code: "P", PercentOff: 15, ExpiresAt: t0.Add(time.Hour), MaxRedemptions: 2}
	fixed := Coupon{Code: "F", AmountOffCents: 5000, MinSubtotalCents: 1000, ExpiresAt: t0.Add(time.Hour), MaxRedemptions: 2}
	tests := []struct {
		name     string
		c        Coupon
		subtotal int64
		now      time.Time
		want     int64
		wantErr  error
	}{
		{"percent rounds down", pct, 999, t0, 149, nil},
		{"fixed amount", fixed, 20000, t0, 5000, nil},
		{"fixed never exceeds subtotal", fixed, 3000, t0, 3000, nil},
		{"below minimum", fixed, 999, t0, 0, ErrCouponInvalid},
		{"expired", pct, 1000, t0.Add(time.Hour), 0, ErrCouponInvalid},
		{"used up", Coupon{Code: "U", PercentOff: 10, ExpiresAt: t0.Add(time.Hour), MaxRedemptions: 1, Redemptions: 1}, 1000, t0, 0, ErrCouponExhausted},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.c.DiscountFor(tt.subtotal, tt.now)
			if !errors.Is(err, tt.wantErr) || (tt.wantErr == nil && got != tt.want) {
				t.Fatalf("got %d, %v; want %d, %v", got, err, tt.want, tt.wantErr)
			}
		})
	}
}

func TestApplyCoupon_Totals(t *testing.T) {
	o := Order{Items: []Item{{ProductID: "a", Quantity: 2, UnitPriceCents: 1000}}}
	c := Coupon{Code: "TEN", PercentOff: 10, ExpiresAt: t0.Add(time.Hour), MaxRedemptions: 1}
	if err := o.ApplyCoupon(c, t0); err != nil {
		t.Fatal(err)
	}
	if o.SubtotalCents() != 2000 || o.Discount != (Discount{CouponCode: "TEN", Cents: 200}) || o.TotalCents() != 1800 {
		t.Fatalf("subtotal %d, discount %+v, total %d", o.SubtotalCents(), o.Discount, o.TotalCents())
	}
}
