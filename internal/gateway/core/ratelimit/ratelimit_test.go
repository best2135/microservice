package ratelimit_test

import (
	"testing"
	"time"

	"github.com/drew/microservice/internal/gateway/core/ratelimit"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time          { return c.t }
func (c *clock) advance(d time.Duration) { c.t = c.t.Add(d) }
func allowN(l *ratelimit.Limiter, key string, n int) (allowed int) {
	for range n {
		if ok, _ := l.Allow(key); ok {
			allowed++
		}
	}
	return allowed
}

func TestBurstThenRefill(t *testing.T) {
	c := &clock{time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	l := ratelimit.New(2, 5, c.now) // 2/s, bursts of 5

	if got := allowN(l, "alice", 10); got != 5 {
		t.Fatalf("burst: allowed %d of 10, want 5", got)
	}
	ok, wait := l.Allow("alice")
	if ok || wait != 500*time.Millisecond {
		t.Fatalf("empty bucket: ok=%v wait=%v, want false and 500ms (one token at 2/s)", ok, wait)
	}

	c.advance(time.Second) // two tokens back
	if got := allowN(l, "alice", 5); got != 2 {
		t.Errorf("after 1s: allowed %d, want 2", got)
	}
	c.advance(time.Hour) // refills only up to the burst
	if got := allowN(l, "alice", 10); got != 5 {
		t.Errorf("after an hour: allowed %d, want 5 (capped at burst)", got)
	}
}

func TestKeysAreIndependent(t *testing.T) {
	c := &clock{time.Unix(0, 0)}
	l := ratelimit.New(1, 2, c.now)
	allowN(l, "alice", 10)
	if got := allowN(l, "bob", 10); got != 2 {
		t.Errorf("bob allowed %d, want his own burst of 2", got)
	}
}

func TestDisabled(t *testing.T) {
	l := ratelimit.New(0, 1, time.Now)
	if got := allowN(l, "alice", 1000); got != 1000 {
		t.Errorf("rate 0 allowed %d of 1000, want all", got)
	}
}

func TestIdleBucketsAreForgotten(t *testing.T) {
	c := &clock{time.Unix(0, 0)}
	l := ratelimit.New(10, 10, c.now)
	for _, k := range []string{"a", "b", "c"} {
		l.Allow(k)
	}
	c.advance(30 * time.Second)
	allowN(l, "c", 10) // c is busy: empty bucket
	c.advance(31 * time.Second)
	l.Allow("d") // triggers the once-a-minute sweep

	// a and b refilled long ago; c refilled too (10/s for 31s); d is new.
	if n := l.Len(); n != 1 {
		t.Errorf("buckets kept = %d, want 1 (only d)", n)
	}
}
