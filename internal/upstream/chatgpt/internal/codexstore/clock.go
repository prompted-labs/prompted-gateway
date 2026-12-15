package codexstore

import (
	"context"
	"time"
)

// Clock is the time source of the re-read machine: the wall clock for expiry
// and the floor, and the pause between transient reads. Tests inject a fake so
// no test waits on real time.
type Clock interface {
	Now() time.Time
	// Sleep pauses for d or until ctx ends, whichever is first, and returns the
	// context's error in the second case.
	Sleep(ctx context.Context, d time.Duration) error
}

// RealClock is the wall-clock Clock.
type RealClock struct{}

// Now returns the current time.
func (RealClock) Now() time.Time { return time.Now() }

// Sleep waits on a timer or the context.
func (RealClock) Sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
