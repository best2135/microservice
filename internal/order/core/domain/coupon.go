package domain

import (
	"fmt"
	"regexp"
	"strings"
	"time"
)

// Coupon is a discount code. Exactly one of PercentOff and AmountOffCents
// is set.
type Coupon struct {
	Code             string
	PercentOff       int   // 1..100
	AmountOffCents   int64 // > 0
	MinSubtotalCents int64
	ExpiresAt        time.Time
	MaxRedemptions   int
	// Redemptions counts orders currently using the coupon; failed and
	// cancelled orders give theirs back.
	Redemptions int
	CreatedAt   time.Time
}

// CouponInput is what an admin provides.
type CouponInput struct {
	Code             string
	PercentOff       int
	AmountOffCents   int64
	MinSubtotalCents int64
	ExpiresAt        time.Time
	MaxRedemptions   int
}

var codePattern = regexp.MustCompile(`^[A-Z0-9_-]{3,32}$`)

// NormalizeCode upper-cases and trims a code as typed by a customer.
func NormalizeCode(code string) string { return strings.ToUpper(strings.TrimSpace(code)) }

// NewCoupon validates in.
func NewCoupon(in CouponInput, now time.Time) (Coupon, error) {
	code := NormalizeCode(in.Code)
	switch {
	case !codePattern.MatchString(code):
		return Coupon{}, fmt.Errorf("%w: code must be 3-32 letters, digits, '-' or '_'", ErrInvalidArgument)
	case (in.PercentOff == 0) == (in.AmountOffCents == 0):
		return Coupon{}, fmt.Errorf("%w: set exactly one of percent_off and amount_off_cents", ErrInvalidArgument)
	case in.PercentOff < 0 || in.PercentOff > 100:
		return Coupon{}, fmt.Errorf("%w: percent_off must be between 1 and 100", ErrInvalidArgument)
	case in.AmountOffCents < 0 || in.MinSubtotalCents < 0:
		return Coupon{}, fmt.Errorf("%w: amounts must not be negative", ErrInvalidArgument)
	case in.MaxRedemptions < 1:
		return Coupon{}, fmt.Errorf("%w: max_redemptions must be at least 1", ErrInvalidArgument)
	case !in.ExpiresAt.After(now):
		return Coupon{}, fmt.Errorf("%w: expires_at must be in the future", ErrInvalidArgument)
	}
	return Coupon{
		Code: code, PercentOff: in.PercentOff, AmountOffCents: in.AmountOffCents,
		MinSubtotalCents: in.MinSubtotalCents, ExpiresAt: in.ExpiresAt.UTC(),
		MaxRedemptions: in.MaxRedemptions, CreatedAt: now,
	}, nil
}

// DiscountFor returns how much c takes off subtotal at now. The discount
// never exceeds the subtotal. The redemption limit is checked here for a
// friendly early error, and enforced atomically by the repository.
func (c Coupon) DiscountFor(subtotal int64, now time.Time) (int64, error) {
	switch {
	case !now.Before(c.ExpiresAt):
		return 0, fmt.Errorf("%w: %s has expired", ErrCouponInvalid, c.Code)
	case subtotal < c.MinSubtotalCents:
		return 0, fmt.Errorf("%w: %s needs an order of at least %d cents", ErrCouponInvalid, c.Code, c.MinSubtotalCents)
	case c.Redemptions >= c.MaxRedemptions:
		return 0, fmt.Errorf("%w: %s", ErrCouponExhausted, c.Code)
	}
	if c.PercentOff > 0 {
		return subtotal * int64(c.PercentOff) / 100, nil // rounds down: in the shop's favour
	}
	return min(c.AmountOffCents, subtotal), nil
}
