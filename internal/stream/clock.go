package stream

import "time"

// Clock is the time seam of the relay and of the adapters' timers. Production code uses RealClock; tests use streamtest.FakeClock so a
// 45 s commit deadline or a 300 s idle timer is exercised without waiting.
type Clock interface {
	// Now returns the current time. Durations measured with it are monotonic when
	// the clock is the real one.
	Now() time.Time
	// NewTimer returns a stopped-on-fire timer that fires once after d.
	NewTimer(d time.Duration) Timer
}

// Timer is a one-shot timer with the Reset/Stop shape of time.Timer.
type Timer interface {
	// C delivers the fire time. It has capacity one.
	C() <-chan time.Time
	// Reset re-arms the timer to fire after d, discarding any undelivered fire.
	Reset(d time.Duration)
	// Stop disarms the timer and discards any undelivered fire.
	Stop()
}

type realClock struct{}

// RealClock is the wall/monotonic clock.
var RealClock Clock = realClock{}

func (realClock) Now() time.Time { return time.Now() }
func (realClock) NewTimer(d time.Duration) Timer {
	return &realTimer{t: time.NewTimer(d)}
}

type realTimer struct{ t *time.Timer }

func (r *realTimer) C() <-chan time.Time { return r.t.C }
func (r *realTimer) Reset(d time.Duration) {
	r.Stop()
	r.t.Reset(d)
}
func (r *realTimer) Stop() {
	if !r.t.Stop() {
		select {
		case <-r.t.C:
		default:
		}
	}
}
