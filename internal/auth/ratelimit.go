package auth

import (
	"sync"
	"time"
)

// failureLimiter throttles failed authentication attempts per client key (source
// IP / connection). It is the mitigating control that goes with the Mode 2
// shape check: because Mode 2 is a shape-check rather than authentication, a
// shape-guessing attempt must at least be observable and throttleable even though
// it cannot be cryptographically prevented at this tier.
//
// It is a per-key token bucket: each failed attempt consumes one token; when a
// key's bucket is empty, further failures are rate-limited (the middleware then
// answers 429 instead of 401). Tokens refill over time. Successful auth never
// consumes a token. The limiter stores only the client key and counters — never
// any credential material.
type failureLimiter struct {
	mu       sync.Mutex
	buckets  map[string]*bucket
	capacity float64 // burst of failed attempts tolerated before throttling
	refill   float64 // tokens restored per second
	now      func() time.Time
}

type bucket struct {
	tokens float64
	last   time.Time
}

// defaultBurst and defaultRefillPerSec give a small burst of failed attempts,
// then throttle to a slow trickle — enough to be forgiving of a mistyped key but
// tight enough to make sustained shape-guessing observable and slow.
const (
	defaultBurst        = 5.0
	defaultRefillPerSec = 0.1 // one token every 10s
)

// limiterOption customizes a failureLimiter (used by tests to inject a clock and
// tighten thresholds deterministically).
type limiterOption func(*failureLimiter)

func withLimiterClock(now func() time.Time) limiterOption {
	return func(l *failureLimiter) { l.now = now }
}

func withLimiterParams(capacity, refillPerSec float64) limiterOption {
	return func(l *failureLimiter) { l.capacity = capacity; l.refill = refillPerSec }
}

func newFailureLimiter(opts ...limiterOption) *failureLimiter {
	l := &failureLimiter{
		buckets:  make(map[string]*bucket),
		capacity: defaultBurst,
		refill:   defaultRefillPerSec,
		now:      time.Now,
	}
	for _, o := range opts {
		o(l)
	}
	return l
}

// recordFailure registers one failed attempt for key and reports whether the key
// is now rate-limited (its bucket was already empty). The first defaultBurst
// failures return false (allowed-but-counted); subsequent ones return true until
// the bucket refills.
func (l *failureLimiter) recordFailure(key string) (limited bool) {
	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.now()
	b, ok := l.buckets[key]
	if !ok {
		b = &bucket{tokens: l.capacity, last: now}
		l.buckets[key] = b
	}
	// Refill for elapsed time, capped at capacity.
	elapsed := now.Sub(b.last).Seconds()
	if elapsed > 0 {
		b.tokens += elapsed * l.refill
		if b.tokens > l.capacity {
			b.tokens = l.capacity
		}
		b.last = now
	}
	if b.tokens >= 1 {
		b.tokens -= 1
		return false
	}
	return true
}
