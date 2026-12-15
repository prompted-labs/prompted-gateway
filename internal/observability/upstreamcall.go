package observability

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"regexp"
	"sync"
	"time"
)

// upstreamErrorCodeRE is the charset an `upstream_error_code` must match.
var upstreamErrorCodeRE = regexp.MustCompile(`^[a-z0-9_.-]{1,64}$`)

// SanitizeUpstreamErrorCode returns code when it matches ^[a-z0-9_.-]{1,64}$ and
// "" otherwise. The source is only ever the upstream's structured error-code field
// or a stop reason; upstream message text is never copied.
func SanitizeUpstreamErrorCode(code string) string {
	if upstreamErrorCodeRE.MatchString(code) {
		return code
	}
	return ""
}

// UpstreamCall is one upstream attempt, as the adapter that made it reports it.
// Timings and the status use NotReported (-1) when there was
// none.
type UpstreamCall struct {
	// Kind defaults to CallInference.
	Kind CallKind
	// RouteUpstream and RouteModel are the resolved route; UpstreamProtocol is
	// the protocol spoken.
	RouteUpstream, RouteModel, UpstreamProtocol string
	// Attempt is 1 or 2; 0 means one more than the accumulator has counted.
	Attempt int
	// Status is the HTTP status of the upstream response, or NotReported.
	Status int
	// TTFBMs and DurationMs are the monotonic timings of the attempt.
	TTFBMs, DurationMs int64
	// ResponseID is the upstream's own response id; it is sanitized here.
	ResponseID string
	// ErrorCode is the upstream's structured error code or stop reason; it is
	// sanitized here.
	ErrorCode string
	// Class is `none` on success; a cancelled attempt carries the class
	// CancelClass reports.
	Class ErrorClass
}

// EmitUpstreamCall writes one `upstream_call` record and, for an inference call,
// folds the attempt into the accumulator the context carries (overlay
// records do not change `upstream_attempts`). The batch id and item index come
// from the context; the `request_id` stamp comes from the redacting
// handler.
func EmitUpstreamCall(ctx context.Context, logger *slog.Logger, c UpstreamCall) {
	if c.Kind == "" {
		c.Kind = CallInference
	}
	if c.Class == "" {
		c.Class = ClassNone
	}
	if a := AccumulatorFrom(ctx); a != nil && c.Kind == CallInference {
		c.Attempt = a.noteUpstream(c)
	}
	if c.Attempt <= 0 {
		c.Attempt = 1
	}
	if logger == nil {
		return
	}
	batchID, index := BatchFrom(ctx)
	level := slog.LevelInfo
	if c.Class == ClassInternal {
		level = slog.LevelError
	}
	logger.LogAttrs(ctx, level, EventUpstreamCall,
		slog.String("event", EventUpstreamCall),
		slog.Int("log_schema", LogSchema),
		slog.String("call_kind", string(c.Kind)),
		slog.String("route_upstream", c.RouteUpstream),
		slog.String("route_model", c.RouteModel),
		slog.String("upstream_protocol", c.UpstreamProtocol),
		slog.Int("attempt", c.Attempt),
		slog.Int("upstream_status", c.Status),
		slog.Int64("upstream_ttfb_ms", c.TTFBMs),
		slog.Int64("upstream_duration_ms", c.DurationMs),
		slog.String("upstream_response_id", SanitizeUpstreamID(c.ResponseID, MaxUpstreamResponseIDBytes)),
		slog.String("upstream_error_code", SanitizeUpstreamErrorCode(c.ErrorCode)),
		slog.String("error_class", string(c.Class)),
		slog.String("batch_id", batchID),
		slog.Int("batch_item_index", index),
	)
}

// UpstreamTimer takes the upstream timings on the monotonic clock:
// start immediately before the round trip, TTFB at the first response-body byte
// read, duration at EOF, error or close.
type UpstreamTimer struct {
	mu        sync.Mutex
	start     time.Time
	firstByte time.Time
	end       time.Time
	readErr   error
	onDone    func()
}

// StartUpstream starts the timer. Call it immediately before the transport round
// trip.
func StartUpstream() *UpstreamTimer { return &UpstreamTimer{start: time.Now()} }

// WrapBody returns a body that stamps the first byte read and the end of the body.
// onDone, when non-nil, runs once when the body ends (EOF, a read error or Close),
// so the caller can emit the `upstream_call` record after the timings are final.
func (t *UpstreamTimer) WrapBody(rc io.ReadCloser, onDone func()) io.ReadCloser {
	t.mu.Lock()
	t.onDone = onDone
	t.mu.Unlock()
	return &timedBody{rc: rc, t: t}
}

// Finish ends the timer for an attempt that produced no body (a failed round
// trip). It is idempotent.
func (t *UpstreamTimer) Finish() { t.finish(nil) }

// TTFBMs is the time to the first response-body byte, or NotReported.
func (t *UpstreamTimer) TTFBMs() int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.firstByte.IsZero() {
		return NotReported
	}
	return t.firstByte.Sub(t.start).Milliseconds()
}

// DurationMs is the time to the end of the attempt, or the time so far when it
// has not ended.
func (t *UpstreamTimer) DurationMs() int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	end := t.end
	if end.IsZero() {
		end = time.Now()
	}
	return end.Sub(t.start).Milliseconds()
}

// ReadErr returns the first non-EOF error the body returned, or nil. A caller
// uses it to tell a dropped connection from an upstream that ended cleanly.
func (t *UpstreamTimer) ReadErr() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.readErr
}

func (t *UpstreamTimer) markFirstByte() {
	t.mu.Lock()
	if t.firstByte.IsZero() {
		t.firstByte = time.Now()
	}
	t.mu.Unlock()
}

func (t *UpstreamTimer) finish(readErr error) {
	t.mu.Lock()
	if t.end.IsZero() {
		t.end = time.Now()
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			t.readErr = readErr
		}
		done := t.onDone
		t.mu.Unlock()
		if done != nil {
			done()
		}
		return
	}
	t.mu.Unlock()
}

type timedBody struct {
	rc io.ReadCloser
	t  *UpstreamTimer
}

func (b *timedBody) Read(p []byte) (int, error) {
	n, err := b.rc.Read(p)
	if n > 0 {
		b.t.markFirstByte()
	}
	if err != nil {
		b.t.finish(err)
	}
	return n, err
}

func (b *timedBody) Close() error {
	err := b.rc.Close()
	b.t.finish(nil)
	return err
}
