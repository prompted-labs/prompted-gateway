package server

import (
	"testing"
	"time"
)

func TestTokenBucketAllowsThenThrottles(t *testing.T) {
	now := time.Unix(0, 0)
	clock := func() time.Time { return now }
	// capacity 2, refill 2/min.
	b := newTokenBucket(rateLimitConfig{RequestsPerMinute: 2}, clock)

	s1 := b.take()
	if !s1.Allowed || s1.Limit != 2 || s1.Remaining != 1 {
		t.Fatalf("first take = %+v, want allowed limit=2 remaining=1", s1)
	}
	s2 := b.take()
	if !s2.Allowed || s2.Remaining != 0 {
		t.Fatalf("second take = %+v, want allowed remaining=0", s2)
	}
	s3 := b.take()
	if s3.Allowed {
		t.Fatalf("third take = %+v, want throttled", s3)
	}
	if s3.RetryAfterSeconds <= 0 {
		t.Errorf("throttled state must set a positive retry-after, got %d", s3.RetryAfterSeconds)
	}
}

func TestTokenBucketRefillsOverTime(t *testing.T) {
	now := time.Unix(0, 0)
	clock := func() time.Time { return now }
	b := newTokenBucket(rateLimitConfig{RequestsPerMinute: 60}, clock) // 1/sec

	// Drain the bucket.
	for i := 0; i < 60; i++ {
		b.take()
	}
	if st := b.take(); st.Allowed {
		t.Fatal("bucket should be drained")
	}

	// Advance 2 seconds → ~2 tokens refill.
	now = now.Add(2 * time.Second)
	if st := b.take(); !st.Allowed {
		t.Errorf("token should have refilled after 2s, got %+v", st)
	}
}

func TestTokenBucketDisabled(t *testing.T) {
	b := newTokenBucket(rateLimitConfig{RequestsPerMinute: -1}, nil)
	for i := 0; i < 100; i++ {
		st := b.take()
		if !st.Allowed || !st.Disabled {
			t.Fatalf("disabled limiter must always allow: %+v", st)
		}
	}
}

func TestTokenBucketDefaultsGenerous(t *testing.T) {
	b := newTokenBucket(rateLimitConfig{RequestsPerMinute: 0}, nil)
	st := b.take()
	if !st.Allowed {
		t.Fatal("default limiter should allow ordinary traffic")
	}
	if st.Limit != defaultRequestsPerMinute {
		t.Errorf("default limit = %d, want %d", st.Limit, defaultRequestsPerMinute)
	}
}
