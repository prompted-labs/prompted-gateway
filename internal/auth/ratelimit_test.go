package auth

import (
	"testing"
	"time"
)

func TestFailureLimiterBurstThenThrottle(t *testing.T) {
	now := time.Unix(0, 0)
	l := newFailureLimiter(
		withLimiterClock(func() time.Time { return now }),
		withLimiterParams(3, 0), // burst 3, no refill
	)

	for i := 0; i < 3; i++ {
		if l.recordFailure("1.2.3.4") {
			t.Fatalf("failure %d should be allowed within burst", i+1)
		}
	}
	if !l.recordFailure("1.2.3.4") {
		t.Fatal("4th failure should be rate-limited after burst is exhausted")
	}
}

func TestFailureLimiterIsPerKey(t *testing.T) {
	now := time.Unix(0, 0)
	l := newFailureLimiter(
		withLimiterClock(func() time.Time { return now }),
		withLimiterParams(1, 0),
	)

	if l.recordFailure("a") {
		t.Fatal("first failure for key a should be allowed")
	}
	if !l.recordFailure("a") {
		t.Fatal("second failure for key a should be limited")
	}
	// A different source key has its own independent bucket.
	if l.recordFailure("b") {
		t.Fatal("first failure for key b should be allowed (independent bucket)")
	}
}

func TestFailureLimiterRefillsOverTime(t *testing.T) {
	now := time.Unix(0, 0)
	l := newFailureLimiter(
		withLimiterClock(func() time.Time { return now }),
		withLimiterParams(1, 1), // 1 token capacity, refill 1/sec
	)

	if l.recordFailure("k") { // consumes the only token
		t.Fatal("first failure should be allowed")
	}
	if !l.recordFailure("k") { // empty => limited
		t.Fatal("immediate second failure should be limited")
	}
	now = now.Add(2 * time.Second) // refill past 1 token
	if l.recordFailure("k") {
		t.Fatal("after refill window the attempt should be allowed again")
	}
}
