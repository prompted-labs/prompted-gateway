// Package streamtest holds test doubles for the stream package: a manually
// advanced clock so timer contracts (commit deadline, ping, idle and
// first-event timers) are tested without real waiting. It is imported by tests
// only.
package streamtest

import (
	"sort"
	"sync"
	"time"

	"github.com/prompted-labs/prompted-gateway/internal/stream"
)

// FakeClock is a stream.Clock advanced only by Advance.
type FakeClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*fakeTimer
}

// NewFakeClock returns a clock starting at a fixed instant.
func NewFakeClock() *FakeClock {
	return &FakeClock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
}

// Now implements stream.Clock.
func (c *FakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// NewTimer implements stream.Clock.
func (c *FakeClock) NewTimer(d time.Duration) stream.Timer {
	t := &fakeTimer{c: c, ch: make(chan time.Time, 1)}
	c.mu.Lock()
	t.deadline = c.now.Add(d)
	t.armed = true
	c.timers = append(c.timers, t)
	c.mu.Unlock()
	return t
}

// Armed reports how many timers are currently armed.
func (c *FakeClock) Armed() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, t := range c.timers {
		if t.armed {
			n++
		}
	}
	return n
}

// BlockUntilArmed waits (real time, bounded) until at least n timers are armed,
// so a test advances the clock only after the code under test has registered its
// timers. It reports false on timeout.
func (c *FakeClock) BlockUntilArmed(n int) bool {
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if c.Armed() >= n {
			return true
		}
		time.Sleep(time.Millisecond)
	}
	return false
}

// Advance moves the clock forward by d, firing every timer whose deadline falls
// inside the window in deadline order. Between firings it yields briefly so the
// code under test can react and arm new timers (a ping loop re-arms after each
// ping) before the clock moves on.
func (c *FakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	target := c.now.Add(d)
	c.mu.Unlock()
	for {
		c.mu.Lock()
		var due []*fakeTimer
		for _, t := range c.timers {
			if t.armed && !t.deadline.After(target) {
				due = append(due, t)
			}
		}
		if len(due) == 0 {
			c.now = target
			c.mu.Unlock()
			return
		}
		sort.Slice(due, func(i, j int) bool { return due[i].deadline.Before(due[j].deadline) })
		t := due[0]
		if t.deadline.After(c.now) {
			c.now = t.deadline
		}
		t.armed = false
		select {
		case t.ch <- c.now:
		default:
		}
		c.mu.Unlock()
		time.Sleep(2 * time.Millisecond)
	}
}

type fakeTimer struct {
	c        *FakeClock
	ch       chan time.Time
	deadline time.Time
	armed    bool
}

func (t *fakeTimer) C() <-chan time.Time { return t.ch }

func (t *fakeTimer) Reset(d time.Duration) {
	t.c.mu.Lock()
	defer t.c.mu.Unlock()
	t.drain()
	t.deadline = t.c.now.Add(d)
	if !t.armed {
		t.armed = true
	}
	found := false
	for _, x := range t.c.timers {
		if x == t {
			found = true
		}
	}
	if !found {
		t.c.timers = append(t.c.timers, t)
	}
}

func (t *fakeTimer) Stop() {
	t.c.mu.Lock()
	defer t.c.mu.Unlock()
	t.armed = false
	t.drain()
}

func (t *fakeTimer) drain() {
	select {
	case <-t.ch:
	default:
	}
}
