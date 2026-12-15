package stream

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"
)

// Liveness contract values. They are data: a later adjustment changes a
// default.
const (
	// DefaultCommitDeadline is GATEWAY_COMMIT_DEADLINE_SECONDS' default.
	DefaultCommitDeadline = 45 * time.Second
	// MinCommitDeadlineSeconds and MaxCommitDeadlineSeconds bound the env value
	// (integer seconds, inclusive). 240 s keeps the deadline under Claude Code's
	// 300 s byte watchdog.
	MinCommitDeadlineSeconds = 5
	MaxCommitDeadlineSeconds = 240
	// DefaultPingInterval is the idle ping for streamed responses after commit.
	DefaultPingInterval = 8 * time.Second
)

// ParseCommitDeadline parses the GATEWAY_COMMIT_DEADLINE_SECONDS value. An empty
// string yields the default. cmd reads the env name and treats an error as a
// startup refusal (exit 1); this package never reads the
// environment.
func ParseCommitDeadline(raw string) (time.Duration, error) {
	if raw == "" {
		return DefaultCommitDeadline, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("commit deadline must be an integer number of seconds from %d to %d", MinCommitDeadlineSeconds, MaxCommitDeadlineSeconds)
	}
	if n < MinCommitDeadlineSeconds || n > MaxCommitDeadlineSeconds {
		return 0, fmt.Errorf("commit deadline must be an integer number of seconds from %d to %d, got %d", MinCommitDeadlineSeconds, MaxCommitDeadlineSeconds, n)
	}
	return time.Duration(n) * time.Second, nil
}

// stream_outcome values. Spelled identically to the logged enum.
const (
	OutcomeComplete         = "complete"
	OutcomeRefused          = "refused"
	OutcomeUpstreamError    = "upstream_error"
	OutcomeClientDisconnect = "client_disconnect"
	OutcomeTimeout          = "timeout"
	OutcomeCapExceeded      = "cap_exceeded"
	OutcomeShutdown         = "shutdown"
)

// Fixed messages of the two errors the relay itself can raise. They are copies
// of closed-table rows (upstream.MsgUpstreamProtocol and MsgUpstreamTruncated);
// a test in package upstream asserts they stay equal, which keeps every
// client message a table entry without an import cycle.
const (
	ProtocolMessage  = "The upstream returned a response the gateway does not understand; see the gateway log"
	TruncatedMessage = "The upstream ended the response before it was complete"
)

// ProtocolError is raised by the relay when a source breaks the event protocol
// (an event with no open block, an interleaved block, a delta of the wrong kind,
// a stop with a block open). It carries no upstream text.
type ProtocolError struct{}

func (*ProtocolError) Error() string             { return ProtocolMessage }
func (*ProtocolError) ErrorClass() string        { return "upstream_protocol" }
func (*ProtocolError) UpstreamErrorCode() string { return "" }

// TruncatedError is raised when a source reports EOF without its terminal EvStop
// (defense in depth: decoders already refuse to).
type TruncatedError struct{}

func (*TruncatedError) Error() string             { return TruncatedMessage }
func (*TruncatedError) ErrorClass() string        { return "upstream_truncated" }
func (*TruncatedError) UpstreamErrorCode() string { return "" }

// Result is what a served stream reports to the request record. Times are integer milliseconds on the monotonic clock, measured from the
// Relay's start (see WithStart); -1 means "never happened".
type Result struct {
	Outcome      string // a stream_outcome value
	ErrorClass   string // "" or "none" when no error
	UpstreamCode string // charset-limited, "" when none
	// Committed reports that the 200 and message_start were written. When false and
	// Serve returned an error, the caller writes the HTTP error status.
	Committed bool

	FirstByteMS        int64 // first byte written to the client (the commit write)
	FirstSubstantiveMS int64 // first substantive event written to the client
	DurationMS         int64

	Usage          Usage
	StopReason     string
	ThinkingBlocks int
	SealedBlocks   int
	ToolCalls      int
}

// RelayOption configures a Relay.
type RelayOption func(*Relay)

// Relay projects neutral events onto the Anthropic Messages SSE sequence. It
// enforces the block-sequencing rules: it assigns contiguous indices from 0 in arrival order,
// never trusts an upstream index, never opens a block no BlockStart opened,
// refuses interleaved blocks, places the signature delta after the last thinking
// delta and before the block stop, and never writes message_stop unless the
// source delivered its terminal stop.
//
// It also owns the two streamed-only liveness contracts: the commit deadline
// and idle pings. Non-streamed requests do not use a Relay;
// they use translate.Assemble.
type Relay struct {
	model          string
	messageID      string
	inputTokens    int
	clock          Clock
	commitDeadline time.Duration
	pingInterval   time.Duration
	errEnvelope    ErrorEnvelopeFunc
	start          time.Time
	shutdownCtx    context.Context
}

// WithRelayModel sets the model echoed in message_start (the requested name).
func WithRelayModel(m string) RelayOption { return func(r *Relay) { r.model = m } }

// WithRelayMessageID sets the message id echoed in message_start.
func WithRelayMessageID(id string) RelayOption { return func(r *Relay) { r.messageID = id } }

// WithRelayInputTokens sets the gateway estimate carried in message_start usage.
func WithRelayInputTokens(n int) RelayOption { return func(r *Relay) { r.inputTokens = n } }

// WithRelayClock injects the clock (tests use streamtest.FakeClock).
func WithRelayClock(c Clock) RelayOption {
	return func(r *Relay) {
		if c != nil {
			r.clock = c
		}
	}
}

// WithCommitDeadline sets the commit deadline. Zero disables it (the default of a
// Relay built without this option).
func WithCommitDeadline(d time.Duration) RelayOption { return func(r *Relay) { r.commitDeadline = d } }

// WithPingInterval overrides the 8 s idle ping.
func WithPingInterval(d time.Duration) RelayOption {
	return func(r *Relay) {
		if d > 0 {
			r.pingInterval = d
		}
	}
}

// WithRelayErrorEnvelope injects the shared error-envelope renderer
// (envelope.StreamErrorEnvelope in production).
func WithRelayErrorEnvelope(fn ErrorEnvelopeFunc) RelayOption {
	return func(r *Relay) {
		if fn != nil {
			r.errEnvelope = fn
		}
	}
}

// WithStart sets the request start used for the first_byte_ms and
// first_substantive_ms measures (the middleware's start). Default: Serve entry.
func WithStart(t time.Time) RelayOption { return func(r *Relay) { r.start = t } }

// WithShutdownContext lets the relay tell a server shutdown from a client
// disconnect when the request context is cancelled (platform-ops: the shutdown
// check comes first).
func WithShutdownContext(ctx context.Context) RelayOption {
	return func(r *Relay) { r.shutdownCtx = ctx }
}

// NewRelay builds a Relay. With no options it has no commit deadline, an 8 s
// ping, the real clock and the package default error envelope.
func NewRelay(opts ...RelayOption) *Relay {
	r := &Relay{
		clock:        RealClock,
		pingInterval: DefaultPingInterval,
		errEnvelope:  defaultErrorEnvelope,
	}
	for _, o := range opts {
		o(r)
	}
	return r
}

// OpenFunc opens the upstream stream. It is the adapter's Open bound to its
// request. It must honour ctx.
type OpenFunc func(ctx context.Context) (Source, error)

type openResult struct {
	src Source
	err error
}

type nextResult struct {
	ev  Event
	err error
}

// Serve opens the upstream and writes the Anthropic SSE response to w.
//
// Pre-commit failure: if open fails before the commit deadline (or no deadline is
// set), Serve writes NOTHING and returns (Result{Outcome: refused}, err); the
// caller renders err as an HTTP status. A writer that cannot flush
// returns ErrNotFlushable before open is called.
//
// Commit: when open returns a source, or the commit deadline passes, Serve writes
// 200, message_start and from then on emits an idle ping whenever nothing was
// written for the ping interval. Failures after commit are in-stream error
// events through the error-envelope seam, with no message_stop. Serve returns a
// nil error for any such handled terminal state; a non-nil error after commit
// means the client is gone (a write failed or ctx ended).
func (r *Relay) Serve(ctx context.Context, w http.ResponseWriter, open OpenFunc) (Result, error) {
	if _, ok := w.(http.Flusher); !ok {
		return Result{Outcome: OutcomeRefused, FirstByteMS: -1, FirstSubstantiveMS: -1}, ErrNotFlushable
	}
	if r.start.IsZero() {
		r.start = r.clock.Now()
	}
	res := Result{FirstByteMS: -1, FirstSubstantiveMS: -1}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	ch := make(chan openResult, 1)
	go func() {
		src, err := open(ctx)
		ch <- openResult{src, err}
	}()
	abandon := func() {
		cancel()
		go func() {
			if or := <-ch; or.src != nil {
				_ = or.src.Close()
			}
		}()
	}

	var deadlineC <-chan time.Time
	if r.commitDeadline > 0 {
		t := r.clock.NewTimer(r.commitDeadline)
		defer t.Stop()
		deadlineC = t.C()
	}

	var sw *sseWriter
	commit := func() error {
		var err error
		sw, err = newSSEWriter(w)
		if err != nil {
			return err
		}
		w.WriteHeader(http.StatusOK)
		if err := r.writeStart(sw); err != nil {
			return err
		}
		res.Committed = true
		res.FirstByteMS = r.since()
		return nil
	}

	var src Source
	select {
	case or := <-ch:
		if or.err != nil {
			fillFromError(&res, or.err)
			res.Outcome = OutcomeRefused
			res.DurationMS = r.since()
			return res, or.err
		}
		src = or.src
		if err := commit(); err != nil {
			_ = src.Close()
			return r.disconnected(res, err), err
		}
	case <-deadlineC:
		if err := commit(); err != nil {
			abandon()
			return r.disconnected(res, err), err
		}
		var err error
		src, err = r.waitCommitted(ctx, sw, ch, &res)
		if err != nil {
			var we *writeError
			if errors.As(err, &we) || ctx.Err() != nil {
				abandon()
				return r.disconnected(res, err), err
			}
			// open failed after commit: an in-stream error, no message_stop.
			return r.terminate(sw, res, err), nil
		}
	case <-ctx.Done():
		abandon()
		res.DurationMS = r.since()
		return r.disconnected(res, ctx.Err()), ctx.Err()
	}
	defer src.Close()

	return r.relay(ctx, sw, src, res)
}

// writeError wraps a client-write failure so it is told apart from an upstream
// failure.
type writeError struct{ err error }

func (e *writeError) Error() string { return e.err.Error() }
func (e *writeError) Unwrap() error { return e.err }

// waitCommitted runs after an early commit: it emits idle pings until open
// returns. It returns the source, or the open error.
func (r *Relay) waitCommitted(ctx context.Context, sw *sseWriter, ch <-chan openResult, res *Result) (Source, error) {
	pt := r.clock.NewTimer(r.pingInterval)
	defer pt.Stop()
	for {
		select {
		case or := <-ch:
			if or.err != nil {
				fillFromError(res, or.err)
				return nil, or.err
			}
			return or.src, nil
		case <-pt.C():
			if err := sw.event("ping", map[string]any{"type": "ping"}); err != nil {
				return nil, &writeError{err}
			}
			pt.Reset(r.pingInterval)
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// relay is the post-open event loop.
func (r *Relay) relay(ctx context.Context, sw *sseWriter, src Source, res Result) (Result, error) {
	chn := make(chan nextResult)
	done := make(chan struct{})
	defer close(done)
	go func() {
		for {
			ev, err := src.Next()
			select {
			case chn <- nextResult{ev, err}:
			case <-done:
				return
			}
			if err != nil || ev.Type == EvStop {
				return
			}
		}
	}()

	pt := r.clock.NewTimer(r.pingInterval)
	defer pt.Stop()

	st := &relayState{index: -1}
	for {
		select {
		case <-pt.C():
			if err := sw.event("ping", map[string]any{"type": "ping"}); err != nil {
				return r.disconnected(res, err), err
			}
			pt.Reset(r.pingInterval)
		case <-ctx.Done():
			res.DurationMS = r.since()
			return r.disconnected(res, ctx.Err()), ctx.Err()
		case nr := <-chn:
			if nr.err != nil {
				if errors.Is(nr.err, io.EOF) {
					// EOF with no terminal stop.
					return r.terminate(sw, res, &TruncatedError{}), nil
				}
				if ctx.Err() != nil {
					res.DurationMS = r.since()
					return r.disconnected(res, ctx.Err()), ctx.Err()
				}
				return r.terminate(sw, res, nr.err), nil
			}
			wrote, finished, perr, werr := r.handle(sw, st, &res, nr.ev)
			if werr != nil {
				return r.disconnected(res, werr), werr
			}
			if perr != nil {
				return r.terminate(sw, res, perr), nil
			}
			if wrote {
				pt.Reset(r.pingInterval)
				if nr.ev.Substantive() && res.FirstSubstantiveMS < 0 {
					res.FirstSubstantiveMS = r.since()
				}
			}
			if finished {
				res.Outcome = OutcomeComplete
				res.ErrorClass = "none"
				res.DurationMS = r.since()
				return res, nil
			}
		}
	}
}

type relayState struct {
	index  int       // index of the most recently opened block, -1 before any
	open   BlockKind // kind of the open block, BlockInvalid when none
	sealed bool      // the open thinking block already carries its material
}

// handle applies one event. It reports whether bytes were written, whether the
// stream is complete, a protocol/upstream error to terminate with, and a client
// write error.
func (r *Relay) handle(sw *sseWriter, st *relayState, res *Result, ev Event) (wrote, done bool, perr error, werr error) {
	w := func(name string, v any) error {
		if err := sw.event(name, v); err != nil {
			return err
		}
		wrote = true
		return nil
	}
	switch ev.Type {
	case EvBlockStart:
		if st.open != BlockInvalid {
			return false, false, &ProtocolError{}, nil
		}
		var cb any
		switch ev.Block {
		case BlockText:
			cb = wireTextBlock{Type: "text"}
		case BlockThinking:
			cb = wireThinkingBlock{Type: "thinking"}
			res.ThinkingBlocks++
		case BlockRedactedThinking:
			if !ev.Material.Present() {
				return false, false, &ProtocolError{}, nil
			}
			cb = newWireRedactedBlock(ev.Material)
			res.ThinkingBlocks++
			res.SealedBlocks++
		case BlockToolUse:
			if ev.ToolID == "" || ev.ToolName == "" {
				return false, false, &ProtocolError{}, nil
			}
			cb = wireToolBlock{Type: "tool_use", ID: ev.ToolID, Name: ev.ToolName, Input: map[string]any{}}
			res.ToolCalls++
		default:
			return false, false, &ProtocolError{}, nil
		}
		st.index++
		st.open = ev.Block
		st.sealed = false
		if err := w("content_block_start", wireBlockStart{Type: "content_block_start", Index: st.index, ContentBlock: cb}); err != nil {
			return false, false, nil, err
		}
	case EvTextDelta:
		if st.open != BlockText {
			return false, false, &ProtocolError{}, nil
		}
		if err := w("content_block_delta", wireBlockDelta{Type: "content_block_delta", Index: st.index, Delta: wireTextDelta{Type: "text_delta", Text: ev.Text}}); err != nil {
			return false, false, nil, err
		}
	case EvThinkingDelta:
		if st.open != BlockThinking || st.sealed {
			return false, false, &ProtocolError{}, nil
		}
		if err := w("content_block_delta", wireBlockDelta{Type: "content_block_delta", Index: st.index, Delta: wireThinkingDelta{Type: "thinking_delta", Thinking: ev.Text}}); err != nil {
			return false, false, nil, err
		}
	case EvReasoningMaterial:
		if st.open != BlockThinking || st.sealed || !ev.Material.Present() {
			return false, false, &ProtocolError{}, nil
		}
		st.sealed = true
		res.SealedBlocks++
		if err := w("content_block_delta", wireBlockDelta{Type: "content_block_delta", Index: st.index, Delta: newWireSignatureDelta(ev.Material)}); err != nil {
			return false, false, nil, err
		}
	case EvToolInputDelta:
		if st.open != BlockToolUse {
			return false, false, &ProtocolError{}, nil
		}
		if err := w("content_block_delta", wireBlockDelta{Type: "content_block_delta", Index: st.index, Delta: wireInputJSONDelta{Type: "input_json_delta", PartialJSON: ev.Text}}); err != nil {
			return false, false, nil, err
		}
	case EvBlockStop:
		if st.open == BlockInvalid {
			return false, false, &ProtocolError{}, nil
		}
		st.open = BlockInvalid
		if err := w("content_block_stop", wireBlockStop{Type: "content_block_stop", Index: st.index}); err != nil {
			return false, false, nil, err
		}
	case EvUsage:
		mergeUsage(&res.Usage, ev.Usage)
	case EvStop:
		if st.open != BlockInvalid || ev.StopReason == "" {
			return false, false, &ProtocolError{}, nil
		}
		res.StopReason = ev.StopReason
		du := wireDeltaUsage{OutputTokens: res.Usage.OutputTokens}
		if res.Usage.InputReported {
			v := res.Usage.InputTokens
			du.InputTokens = &v
		}
		if res.Usage.CacheReadInputReported {
			v := res.Usage.CacheReadInputTokens
			du.CacheReadInputTokens = &v
		}
		if err := w("message_delta", wireMessageDelta{Type: "message_delta", Delta: wireDeltaBody{StopReason: ev.StopReason}, Usage: du}); err != nil {
			return false, false, nil, err
		}
		if err := w("message_stop", map[string]any{"type": "message_stop"}); err != nil {
			return false, false, nil, err
		}
		return true, true, nil, nil
	case EvError:
		if ev.Err == nil {
			return false, false, &ProtocolError{}, nil
		}
		return false, false, ev.Err, nil
	default:
		return false, false, &ProtocolError{}, nil
	}
	return wrote, false, nil, nil
}

func mergeUsage(dst *Usage, src Usage) {
	if src.InputReported {
		dst.InputTokens, dst.InputReported = src.InputTokens, true
	}
	if src.OutputReported {
		dst.OutputTokens, dst.OutputReported = src.OutputTokens, true
	}
	if src.CacheReadInputReported {
		dst.CacheReadInputTokens, dst.CacheReadInputReported = src.CacheReadInputTokens, true
	}
	if src.ReasoningTokensReported {
		dst.ReasoningTokens, dst.ReasoningTokensReported = src.ReasoningTokens, true
	}
}

// terminate writes the in-stream error event (no message_stop) and fills the
// Result. cause is rendered through the shared envelope seam.
func (r *Relay) terminate(sw *sseWriter, res Result, cause error) Result {
	cause = closed(cause)
	fillFromError(&res, cause)
	_ = sw.raw("error", r.errEnvelope(cause))
	switch res.ErrorClass {
	case "cap_exceeded":
		res.Outcome = OutcomeCapExceeded
	case "upstream_timeout":
		res.Outcome = OutcomeTimeout
	default:
		res.Outcome = OutcomeUpstreamError
	}
	res.DurationMS = r.since()
	return res
}

// disconnected fills the Result for a client that is gone or a server shutdown.
func (r *Relay) disconnected(res Result, cause error) Result {
	res.Outcome = OutcomeClientDisconnect
	res.ErrorClass = "client_disconnect"
	if r.shutdownCtx != nil && r.shutdownCtx.Err() != nil {
		res.Outcome = OutcomeShutdown
		res.ErrorClass = "shutdown"
	}
	if res.DurationMS == 0 {
		res.DurationMS = r.since()
	}
	return res
}

func fillFromError(res *Result, err error) {
	var te TypedError
	if errors.As(err, &te) {
		res.ErrorClass = te.ErrorClass()
		res.UpstreamCode = te.UpstreamErrorCode()
		return
	}
	res.ErrorClass = "internal"
}

// InternalError is what the relay renders for a source error that is not a
// TypedError, so a raw Go error string can never reach a client through the
// error event.
type InternalError struct{}

func (*InternalError) Error() string             { return "internal error" }
func (*InternalError) ErrorClass() string        { return "internal" }
func (*InternalError) UpstreamErrorCode() string { return "" }

// closed returns err when it is a TypedError and an InternalError otherwise.
func closed(err error) error {
	var te TypedError
	if errors.As(err, &te) {
		return err
	}
	return &InternalError{}
}

func (r *Relay) since() int64 {
	return r.clock.Now().Sub(r.start).Milliseconds()
}

func (r *Relay) writeStart(sw *sseWriter) error {
	return sw.event("message_start", wireMessageStart{
		Type: "message_start",
		Message: wireMessageObj{
			ID: r.messageID, Type: "message", Role: "assistant", Model: r.model,
			Content: []any{},
			Usage:   wireStartUse{InputTokens: r.inputTokens},
		},
	})
}
