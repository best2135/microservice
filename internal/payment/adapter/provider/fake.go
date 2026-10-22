// Package provider holds PaymentProvider adapters: a fake card processor
// standing in for Stripe/Adyen, and a decorator that instruments any
// provider. A real one would be a third adapter behind the same port.
package provider

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"sync"
	"time"

	"github.com/drew/microservice/internal/payment/core/domain"
	"github.com/drew/microservice/internal/payment/core/port"
)

// ErrUnavailable is a transient failure: the caller should retry.
var ErrUnavailable = errors.New("payment provider unavailable")

// Fake behaves like a card processor with knobs for testing failure paths.
type Fake struct {
	// DeclineOverCents declines any charge above it (0: never decline).
	DeclineOverCents int64
	// FailureRate is the chance (0..1) that a call fails transiently, to
	// exercise retries.
	FailureRate float64
	// Latency simulates the network round trip.
	Latency time.Duration

	mu       sync.Mutex
	charges  map[string]string // idempotency key -> charge reference
	refunded map[string]bool
	calls    int
}

var _ port.PaymentProvider = (*Fake)(nil)

// Charge is idempotent per key: a repeated key returns the first reference
// and charges nothing more.
func (f *Fake) Charge(ctx context.Context, key, _ string, amountCents int64) (string, error) {
	if err := f.call(ctx); err != nil {
		return "", err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if ref, ok := f.charges[key]; ok {
		return ref, nil
	}
	if f.DeclineOverCents > 0 && amountCents > f.DeclineOverCents {
		return "", fmt.Errorf("%w: insufficient funds", domain.ErrDeclined)
	}
	if f.charges == nil {
		f.charges = map[string]string{}
	}
	ref := "ch_" + randomID()
	f.charges[key] = ref
	return ref, nil
}

// Refund is idempotent per key.
func (f *Fake) Refund(ctx context.Context, key, ref string, _ int64) error {
	if err := f.call(ctx); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.charges[key] != ref {
		return fmt.Errorf("refund %s: no charge %s for this key", key, ref)
	}
	if f.refunded == nil {
		f.refunded = map[string]bool{}
	}
	f.refunded[key] = true
	return nil
}

// Charged reports whether key holds an unrefunded charge (for tests).
func (f *Fake) Charged(key string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.charges[key]
	return ok && !f.refunded[key]
}

// Refunded reports whether key's charge was refunded (for tests).
func (f *Fake) Refunded(key string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.refunded[key]
}

func (f *Fake) call(ctx context.Context) error {
	if f.Latency > 0 {
		select {
		case <-time.After(f.Latency):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	f.mu.Lock()
	f.calls++
	f.mu.Unlock()
	if f.FailureRate > 0 && chance() < f.FailureRate {
		return fmt.Errorf("%w: simulated timeout", ErrUnavailable)
	}
	return nil
}

func chance() float64 {
	n, _ := rand.Int(rand.Reader, big.NewInt(1_000_000))
	return float64(n.Int64()) / 1_000_000
}

func randomID() string { return rand.Text()[:16] }
