package upstream

import (
	"context"
	"errors"
	"sync"
	"time"
)

// Attempt accounting.
//
// An attempt is an inference request handed to the transport round trip. A
// refusal that happens before that hand-off is "not sent": the request record
// says upstream_attempts=0 and no upstream_call record is written. Two seams
// carry the facts from an adapter to the server:
//
//   - the not-sent marker on an error (MarkNotSent / IsNotSent), for a refusal
//     before the hand-off;
//   - an attempt sink the server puts in the call's context (WithAttempts) and an
//     adapter that can make more than one round trip per Open (the ChatGPT store's
//     401 re-read) feeds with NoteAttempt, once per round trip.
//
// An adapter that never calls NoteAttempt makes exactly one round trip per Open
// unless its error is marked not sent; the server reads it that way, so a plain
// failing Open stays at one attempt.

// notSentError marks any error as raised before an upstream request was handed
// to a round trip. It unwraps, so errors.Is / AsError / typed() see through it.
type notSentError struct{ err error }

func (e *notSentError) Error() string { return e.err.Error() }
func (e *notSentError) Unwrap() error { return e.err }

// MarkNotSent marks err as raised before any request was handed to the transport
// round trip. A nil err stays nil. A typed *Error is copied with its NotSent flag
// set; any other error is wrapped.
func MarkNotSent(err error) error {
	if err == nil {
		return nil
	}
	if ue, ok := err.(*Error); ok {
		cp := *ue
		cp.NotSent = true
		return &cp
	}
	if IsNotSent(err) {
		return err
	}
	return &notSentError{err: err}
}

// IsNotSent reports whether err, or anything it wraps, was marked not sent.
func IsNotSent(err error) bool {
	var ns *notSentError
	if errors.As(err, &ns) {
		return true
	}
	if ue, ok := AsError(err); ok {
		return ue.NotSent
	}
	return false
}

// Attempt is one noted round trip.
type Attempt struct {
	Start time.Time
}

// Attempts is the per-call attempt sink. It is safe for concurrent use.
type Attempts struct {
	mu     sync.Mutex
	got    []Attempt
	parent *Attempts
}

type attemptsKey struct{}

// WithAttempts returns ctx carrying a fresh sink, and the sink. When ctx already
// carries a sink, the new one forwards every note to it, so an adapter can count
// its own round trips without hiding them from the server's count.
func WithAttempts(ctx context.Context) (context.Context, *Attempts) {
	parent, _ := ctx.Value(attemptsKey{}).(*Attempts)
	a := &Attempts{parent: parent}
	return context.WithValue(ctx, attemptsKey{}, a), a
}

// NoteAttempt records that an inference request is being handed to a round trip.
// It does nothing when ctx carries no sink.
func NoteAttempt(ctx context.Context) {
	a, _ := ctx.Value(attemptsKey{}).(*Attempts)
	if a == nil {
		return
	}
	a.note(Attempt{Start: time.Now()})
}

func (a *Attempts) note(at Attempt) {
	a.mu.Lock()
	a.got = append(a.got, at)
	a.mu.Unlock()
	if a.parent != nil {
		a.parent.note(at)
	}
}

// Count is the number of noted round trips.
func (a *Attempts) Count() int {
	if a == nil {
		return 0
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.got)
}

// All returns the noted attempts in order.
func (a *Attempts) All() []Attempt {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]Attempt(nil), a.got...)
}
