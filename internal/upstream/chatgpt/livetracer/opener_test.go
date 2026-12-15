//go:build live

package livetracer

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"

	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/internal/codexstore"
	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/tracer"
	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/transport"
)

// The request ceiling and the stop rules. countingOpener sits between the
// tracer's Runner and the production transport and implements tracer.Opener, so
// the transport stays untouched. It refuses the (ceiling+1)th Open before the
// transport is called, and after any stop it refuses every further Open and
// cancels the run's context so the Runner ends.

// The closed list of stop words that may reach the terminal.
const (
	stopIdentity     = "identity"
	stopRateLimited  = "rate_limited"
	stopConsecutive  = "consecutive_failures"
	stopCeiling      = "ceiling"
	stopStore        = "store"
	stopDeadline     = "deadline"
	stopCancelled    = "cancelled"
	stopNoModel      = "no_model"  // every model of the ping list was refused
	stopLiteBody     = "lite_body" // no body A was accepted but a body B was: the run ends after the ping phase
	maxConsecutiveNA = 2           // two consecutive non-accepted steps end the run
)

// liveOpens is the process-wide count of Opens that reached the transport. It is
// a package-level atomic so a second run inside one process cannot reset it.
var liveOpens atomic.Int64

// errRunStopped is the fixed error of a refused Open.
var errRunStopped = errors.New("live: the run was stopped")

type countingOpener struct {
	next    tracer.Opener
	ceiling int64
	opens   *atomic.Int64
	cancel  context.CancelFunc

	mu       sync.Mutex
	stop     string
	failures int
	// prior is the failure count before the most recent accepted open reset it. A
	// ping whose stream then ended in a failure event puts it back
	// (noteModelRefused) or adds one to it (noteCounted), so the failure is
	// accounted as if it were the open's own.
	prior int

	// pinging is true while the model ping phase runs. In that phase a refusal of
	// the model itself is an expected outcome: it is recorded, it is not a stop
	// and it does not count toward the two-consecutive-failures rule.
	pinging bool
	// body names the ping body the opens now belong to: liveBodyA, or liveBodyB
	// while the second-arrangement pings run. It only labels the record.
	body string
	// obs is what each Open that reached the transport showed, in order. It is
	// written before any stop cancels the run's context, so a stop never blanks
	// the evidence of the step it ended on.
	obs []openObs
}

// openObs is what one Open showed: names, enum words and numbers only. Code and
// Type are charset-checked and bounded by liveWord before they are stored.
type openObs struct {
	N        int    `json:"open"`
	Accepted bool   `json:"accepted"`
	Status   int    `json:"status,omitempty"`
	Code     string `json:"error_code,omitempty"`
	Type     string `json:"error_type,omitempty"`
	Class    string `json:"error_class,omitempty"`
	// Body is the ping body of the open: "a" or "b".
	Body string `json:"body"`
	// Media and HeaderNames are set only for a protocol refusal: the closed media
	// word and the bounded header names (names only), after re-validation here.
	Media       string   `json:"media,omitempty"`
	HeaderNames []string `json:"header_names,omitempty"`
	// protocol is true when the open failed with a transport protocol refusal, by
	// the typed kind. It is not archived. It is what decides whether a body B is
	// sent for this id (the trigger for the second ping body); the media word and
	// the names decide nothing.
	protocol bool
}

// liveProtocolRefusal is what a transport protocol refusal reports: its kind, the
// status, the closed media word and the header names. It is a local interface so a
// proof can hand the boundary a stand-in with hostile values; the real one is
// *transport.Error. The kind is what the ping rule tests, never the class string.
type liveProtocolRefusal interface {
	Kind() transport.Kind
	Status() int
	Media() transport.Media
	HeaderNames() []string
}

// liveProtocolOf returns the refusal when err is a transport protocol refusal.
func liveProtocolOf(err error) (liveProtocolRefusal, bool) {
	var pr liveProtocolRefusal
	if errors.As(err, &pr) && pr.Kind() == transport.KindProtocol {
		return pr, true
	}
	return nil, false
}

// setPinging switches the ping phase on or off.
func (o *countingOpener) setPinging(on bool) {
	o.mu.Lock()
	o.pinging = on
	o.mu.Unlock()
}

// setBody labels the opens that follow with the ping body they carry.
func (o *countingOpener) setBody(word string) {
	o.mu.Lock()
	o.body = word
	o.mu.Unlock()
}

// observations returns a copy of the per-open observations.
func (o *countingOpener) observations() []openObs {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]openObs(nil), o.obs...)
}

// liveModelRefused reports whether a rejection is the refusal of the model value
// itself: a 400 or 404 whose structured code is model_not_found.
func liveModelRefused(se *transport.StatusError) bool {
	return (se.Status == 400 || se.Status == 404) && se.Code == "model_not_found"
}

// liveClassOf names a failed Open's class when it was not a status.
func liveClassOf(err error) string {
	var c interface{ ErrorClass() string }
	switch {
	case errors.Is(err, codexstore.ErrStoreExpired), errors.Is(err, codexstore.ErrStoreInvalid), errors.Is(err, codexstore.ErrHostNotPinned):
		return "store"
	case errors.As(err, &c):
		return liveWord(c.ErrorClass())
	}
	return "request_error"
}

// newCountingOpener wraps next. opens is the counter that bounds it (liveOpens in
// the live run); cancel, if not nil, ends the run when a stop rule fires.
func newCountingOpener(next tracer.Opener, ceiling int64, opens *atomic.Int64, cancel context.CancelFunc) *countingOpener {
	return &countingOpener{next: next, ceiling: ceiling, opens: opens, cancel: cancel, body: liveBodyA}
}

// stopped returns the stop word, or "" while the run may go on.
func (o *countingOpener) stopped() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.stop
}

// halt records the first stop reason and ends the run.
func (o *countingOpener) halt(word string) {
	o.mu.Lock()
	if o.stop == "" {
		o.stop = word
	}
	o.mu.Unlock()
	if o.cancel != nil {
		o.cancel()
	}
}

// Open sends one request through the transport, within the ceiling and the rules.
func (o *countingOpener) Open(ctx context.Context, body []byte) (*transport.Stream, error) {
	if o.stopped() != "" {
		return nil, errRunStopped
	}
	for {
		cur := o.opens.Load()
		if cur >= o.ceiling {
			o.halt(stopCeiling)
			return nil, errRunStopped
		}
		if o.opens.CompareAndSwap(cur, cur+1) {
			break
		}
	}
	st, err := o.next.Open(ctx, body)
	o.observe(ctx, err)
	return st, err
}

// observe records and applies the stop rules to one Open's outcome. The record is
// taken first, before any halt cancels the run, so the evidence of the step a stop
// ends on is kept.
func (o *countingOpener) observe(ctx context.Context, err error) {
	var se *transport.StatusError
	o.mu.Lock()
	body := o.body
	o.mu.Unlock()
	rec := openObs{N: int(o.opens.Load()), Accepted: err == nil, Body: body}
	if err != nil {
		if errors.As(err, &se) {
			rec.Status, rec.Code, rec.Type = se.Status, liveWord(se.Code), liveWord(se.Type)
			if se.Code == "" {
				rec.Code = ""
			}
			if se.Type == "" {
				rec.Type = ""
			}
		} else {
			rec.Class = liveClassOf(err)
			if pr, ok := liveProtocolOf(err); ok {
				rec.protocol = true
				rec.Status, rec.Media, rec.HeaderNames = liveStatus(pr.Status()), liveMedia(string(pr.Media())), liveNames(pr.HeaderNames())
			}
		}
	}
	o.mu.Lock()
	o.obs = append(o.obs, rec)
	pinging := o.pinging
	o.mu.Unlock()
	if err == nil {
		o.mu.Lock()
		o.prior = o.failures
		o.failures = 0
		o.mu.Unlock()
		return
	}
	switch {
	case ctx.Err() != nil:
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			o.halt(stopDeadline)
		} else {
			o.halt(stopCancelled)
		}
		return
	case errors.Is(err, codexstore.ErrStoreExpired), errors.Is(err, codexstore.ErrStoreInvalid), errors.Is(err, codexstore.ErrHostNotPinned):
		o.halt(stopStore)
		return
	case errors.As(err, &se) && se.Status == 429:
		o.halt(stopRateLimited)
		return
	case errors.As(err, &se) && liveIdentityPoint(se):
		o.halt(stopIdentity)
		return
	case pinging && errors.As(err, &se) && liveModelRefused(se):
		return // expected in the ping phase: recorded, not a stop, not counted
	case pinging && liveIsProtocolRefusal(err):
		return // a protocol refusal in the ping phase: recorded, not a stop, not counted
	}
	o.mu.Lock()
	o.failures++
	n := o.failures
	o.mu.Unlock()
	if n >= maxConsecutiveNA {
		o.halt(stopConsecutive)
	}
}

// noteModelRefused accounts a ping whose stream carried the model refusal: it is
// recorded, it neither counts toward nor resets the two-failures rule, so the
// count the accepted open reset is put back.
func (o *countingOpener) noteModelRefused() {
	o.mu.Lock()
	o.failures = o.prior
	o.mu.Unlock()
}

// noteCounted accounts a ping whose stream ended in a counted failure: one
// failure on top of the count before the open, and two in a row end the run,
// exactly as a failed open does.
func (o *countingOpener) noteCounted() {
	o.mu.Lock()
	o.failures = o.prior + 1
	n := o.failures
	o.mu.Unlock()
	if n >= maxConsecutiveNA {
		o.halt(stopConsecutive)
	}
}

// liveIsProtocolRefusal reports whether err is a transport protocol refusal, by its
// typed kind (transport.KindProtocol) and never by comparing the class string.
func liveIsProtocolRefusal(err error) bool {
	_, ok := liveProtocolOf(err)
	return ok
}

// liveIdentityPoint reports the identity stop: a 403, or a structured error
// field that names the client. The Runner applies the same rule and ends the run;
// the wrapper applies it too so that it refuses every further Open itself.
func liveIdentityPoint(se *transport.StatusError) bool {
	if se.Status == 403 {
		return true
	}
	return liveIdentityHits([]byte(se.Code+" "+se.Type+" "+se.Param)) > 0
}

// finalStop names why a run ended: the wrapper's own stop first, then what the
// Runner returned, then the context. "" means the run completed.
func finalStop(o *countingOpener, runErr error, ctx context.Context) string {
	if w := o.stopped(); w != "" {
		return w
	}
	var stop *tracer.StopError
	switch {
	case runErr == nil:
		return ""
	case errors.As(runErr, &stop):
		if stop.Reason == tracer.StopRateLimited {
			return stopRateLimited
		}
		return stopIdentity
	case errors.Is(runErr, context.DeadlineExceeded), errors.Is(ctx.Err(), context.DeadlineExceeded):
		return stopDeadline
	case errors.Is(runErr, context.Canceled), ctx.Err() != nil:
		return stopCancelled
	}
	return stopStore
}
