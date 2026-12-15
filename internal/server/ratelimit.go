package server

import (
	"sync"
	"time"
)

// tokenBucket is a real token-bucket rate limiter backing the
// anthropic-ratelimit-* response headers. It is genuinely stateful: each allowed
// request consumes a token, tokens refill continuously at refillPerSec, and the
// emitted headers reflect the ACTUAL bucket state — never fabricated numbers.
type tokenBucket struct {
	mu           sync.Mutex
	capacity     float64
	tokens       float64
	refillPerSec float64
	last         time.Time
	now          func() time.Time
}

// rateLimitConfig configures the request rate limiter. A zero RequestsPerMinute
// means the default (defaultRequestsPerMinute, 1000 a minute); only a negative one
// disables limiting (Limit==0 is then reported as "unlimited" and no request is
// ever throttled). So the zero value never switches limiting off by accident: a
// deployment that did not set a rate gets the generous default, and disabling is
// always an explicit choice.
type rateLimitConfig struct {
	// RequestsPerMinute is the sustained request rate and the bucket capacity
	// (burst == one minute of requests). 0 selects the default; <0 disables
	// limiting.
	RequestsPerMinute int
}

// defaultRequestsPerMinute is a generous default so the limiter emits honest
// headers without throttling ordinary traffic. Deployers tune it via config.
const defaultRequestsPerMinute = 1000

func newTokenBucket(cfg rateLimitConfig, now func() time.Time) *tokenBucket {
	if now == nil {
		now = time.Now
	}
	rpm := cfg.RequestsPerMinute
	if rpm == 0 {
		rpm = defaultRequestsPerMinute
	}
	if rpm < 0 {
		rpm = 0 // explicit disable
	}
	cap := float64(rpm)
	return &tokenBucket{
		capacity:     cap,
		tokens:       cap,
		refillPerSec: cap / 60.0,
		last:         now(),
		now:          now,
	}
}

// rateState is a snapshot of the bucket after an allow/deny decision, used to set
// the response headers honestly.
type rateState struct {
	// Disabled reports that no limit is enforced (RequestsPerMinute <= 0).
	Disabled bool
	// Allowed reports whether this request was permitted.
	Allowed bool
	// Limit is the per-minute request limit (bucket capacity).
	Limit int
	// Remaining is the whole-token count left after this decision.
	Remaining int
	// ResetSeconds is the whole seconds until the bucket refills to capacity.
	ResetSeconds int
	// RetryAfterSeconds is the seconds until at least one token is available;
	// meaningful only when Allowed is false.
	RetryAfterSeconds int
}

// take attempts to consume one token, refilling by elapsed time first, and
// returns the resulting honest state snapshot.
func (b *tokenBucket) take() rateState {
	if b.capacity <= 0 {
		return rateState{Disabled: true, Allowed: true}
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	now := b.now()
	elapsed := now.Sub(b.last).Seconds()
	if elapsed > 0 {
		b.tokens += elapsed * b.refillPerSec
		if b.tokens > b.capacity {
			b.tokens = b.capacity
		}
		b.last = now
	}

	st := rateState{Limit: int(b.capacity)}

	if b.tokens >= 1 {
		b.tokens -= 1
		st.Allowed = true
	} else {
		st.Allowed = false
		// Seconds until one token accrues.
		if b.refillPerSec > 0 {
			st.RetryAfterSeconds = int((1-b.tokens)/b.refillPerSec) + 1
		} else {
			st.RetryAfterSeconds = 1
		}
	}

	st.Remaining = int(b.tokens)
	// Seconds until the bucket is full again (the reset horizon).
	if b.refillPerSec > 0 {
		st.ResetSeconds = int((b.capacity - b.tokens) / b.refillPerSec)
	}
	return st
}
