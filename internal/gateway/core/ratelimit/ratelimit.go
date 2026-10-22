// Package ratelimit is a token-bucket limiter keyed by caller.
//
// Each key (a user, or an IP for anonymous callers) has a bucket holding up
// to Burst tokens that refills at Rate per second; a request takes one
// token. Short bursts are fine, a sustained flood is not: a client that
// keeps going faster than Rate gets 429s until it slows down.
//
// State is in memory, per gateway replica, so with N replicas a client can
// get up to N× the rate. That's the usual trade-off for a gateway (no
// shared store on the hot path); a shared limit would need Redis or similar.
package ratelimit

import (
	"math"
	"sync"
	"time"
)

// Limiter is safe for concurrent use.
type Limiter struct {
	rate  float64 // tokens per second
	burst float64
	now   func() time.Time

	mu        sync.Mutex
	buckets   map[string]*bucket
	lastSweep time.Time
}

type bucket struct {
	tokens float64
	at     time.Time // when tokens was last brought up to date
}

// New returns a limiter allowing rate requests per second with bursts of
// up to burst. A rate of zero or less disables limiting. now is the clock
// (time.Now in production).
func New(rate float64, burst int, now func() time.Time) *Limiter {
	if burst < 1 {
		burst = 1
	}
	return &Limiter{rate: rate, burst: float64(burst), now: now, buckets: make(map[string]*bucket), lastSweep: now()}
}

// Allow takes a token from key's bucket. If there is none, it reports how
// long until there will be (for a Retry-After header).
func (l *Limiter) Allow(key string) (ok bool, retryAfter time.Duration) {
	if l.rate <= 0 {
		return true, 0
	}
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.sweep(now)

	b, found := l.buckets[key]
	if !found {
		b = &bucket{tokens: l.burst, at: now}
		l.buckets[key] = b
	}
	b.tokens = math.Min(l.burst, b.tokens+now.Sub(b.at).Seconds()*l.rate)
	b.at = now
	if b.tokens >= 1 {
		b.tokens--
		return true, 0
	}
	wait := time.Duration((1 - b.tokens) / l.rate * float64(time.Second))
	return false, wait
}

// sweep forgets buckets that have refilled completely: a full bucket and a
// missing one behave the same, so memory stays proportional to the callers
// active in the last refill period rather than to everyone ever seen.
func (l *Limiter) sweep(now time.Time) {
	if now.Sub(l.lastSweep) < time.Minute {
		return
	}
	l.lastSweep = now
	for k, b := range l.buckets {
		if b.tokens+now.Sub(b.at).Seconds()*l.rate >= l.burst {
			delete(l.buckets, k)
		}
	}
}

// Len returns the number of buckets held (for tests and metrics).
func (l *Limiter) Len() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.buckets)
}
