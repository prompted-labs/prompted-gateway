package observability

import (
	"context"
	"errors"
)

// Cancellation causes. The server base context is cancelled with ErrShutdown and a
// batch's context with ErrBatchCanceled, so a layer that sees a cancelled context
// can tell a shutdown, a batch cancel and a client disconnect apart.
var (
	// ErrShutdown is the cause the server base context is cancelled with.
	ErrShutdown = errors.New("gateway shutting down")
	// ErrBatchCanceled is the cause a batch's context is cancelled with.
	ErrBatchCanceled = errors.New("batch canceled")
)

type (
	accumulatorKey struct{}
	batchKey       struct{}
	serverBaseKey  struct{}
)

type batchInfo struct {
	id    string
	index int
}

// WithAccumulator returns a context carrying a. Inner layers write to whichever
// accumulator the context carries: the request's, or a batch item's private one.
func WithAccumulator(ctx context.Context, a *Accumulator) context.Context {
	return context.WithValue(ctx, accumulatorKey{}, a)
}

// AccumulatorFrom returns the accumulator carried by ctx, or nil. Every method of
// *Accumulator is a no-op on nil, so callers need no check.
func AccumulatorFrom(ctx context.Context) *Accumulator {
	a, _ := ctx.Value(accumulatorKey{}).(*Accumulator)
	return a
}

// WithBatch returns a context carrying the batch id and the item index. The
// `upstream_call` records written under it carry both.
func WithBatch(ctx context.Context, batchID string, index int) context.Context {
	return context.WithValue(ctx, batchKey{}, batchInfo{id: batchID, index: index})
}

// BatchFrom returns the batch id and item index carried by ctx. Outside a batch it
// returns "" and -1.
func BatchFrom(ctx context.Context) (id string, index int) {
	if b, ok := ctx.Value(batchKey{}).(batchInfo); ok {
		return b.id, b.index
	}
	return "", NotReported
}

// WithServerBase records the server base context on ctx. CancelClass consults it
// first, so a shutdown is reported as a shutdown even when a batch cancel or a
// client disconnect came earlier (shutdown is checked first).
func WithServerBase(ctx, base context.Context) context.Context {
	return context.WithValue(ctx, serverBaseKey{}, base)
}

// CancelClass classifies a cancelled context. It reports ok=false while ctx is
// live. A shutdown wins over a batch cancel, which wins over a client disconnect.
func CancelClass(ctx context.Context) (class ErrorClass, ok bool) {
	if base, has := ctx.Value(serverBaseKey{}).(context.Context); has && base != nil && base.Err() != nil {
		return ClassShutdown, true
	}
	if ctx.Err() == nil {
		return "", false
	}
	cause := context.Cause(ctx)
	switch {
	case errors.Is(cause, ErrShutdown):
		return ClassShutdown, true
	case errors.Is(cause, ErrBatchCanceled):
		return ClassBatchCanceled, true
	case errors.Is(cause, context.DeadlineExceeded):
		return ClassUpstreamTimeout, true
	default:
		return ClassClientDisconnect, true
	}
}

// OutcomeForClass maps a cancellation class to its `stream_outcome`.
func OutcomeForClass(c ErrorClass) StreamOutcome {
	switch c {
	case ClassShutdown:
		return OutcomeShutdown
	case ClassUpstreamTimeout:
		return OutcomeTimeout
	default:
		return OutcomeClientDisconnect
	}
}
