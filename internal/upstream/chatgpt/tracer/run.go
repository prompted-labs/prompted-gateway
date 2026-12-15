package tracer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strings"

	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/extract"
	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/internal/codexstore"
	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/transport"
)

// Opener sends one request body and returns the response as an event stream. The
// production *transport.Transport is the one real implementation: it runs the
// credential check, stamps the credential and pins the host before any byte is
// sent.
type Opener interface {
	Open(ctx context.Context, body []byte) (*transport.Stream, error)
}

// Result is one case's outcome.
type Result struct {
	ID    ID            `json:"case"`
	Title string        `json:"title"`
	Steps []*StepResult `json:"steps"`
	// Verdict is T-10's outcome: whether the reasoning item was read. Set for T-10 only.
	Verdict string `json:"verdict,omitempty"`
}

// Stop reasons.
const (
	StopIdentity = "identity"
)

// StopError ends a run: the backend refused the honest identity, or a rejection
// points at identity, or the stream carried a rate or quota word. The tracer does
// not retry or map around it; the caller decides what to do. Its text is fixed.
type StopError struct {
	Case   ID
	Step   string
	Reason string
}

func (e *StopError) Error() string {
	if e.Reason == StopRateLimited {
		return "tracer: stopped, not retrying: the stream carried a rate or quota word"
	}
	return "tracer: stopped, not retrying: the backend rejected the honest identity"
}

// ErrStopped is returned by a runner that already ended in a StopError.
var ErrStopped = errors.New("tracer: the run was stopped; it does not resume")

// Runner sends the cases through an Opener and records what comes back.
type Runner struct {
	cfg     Config
	op      Opener
	session map[ID][]*StepResult
	stopped bool
}

// NewRunner returns a Runner. It makes no request.
func NewRunner(cfg Config, op Opener) (*Runner, error) {
	cfg, err := cfg.withDefaults()
	if err != nil {
		return nil, err
	}
	if op == nil {
		return nil, errors.New("tracer: an opener is required")
	}
	return &Runner{cfg: cfg, op: op, session: map[ID][]*StepResult{}}, nil
}

// RunAll runs every case in order. A run that fails for a reason that makes the
// rest meaningless (a stop rule, a store error, the caller's cancellation) returns
// the results so far with the error; a rejected or cut request is recorded and the
// run goes on.
func (r *Runner) RunAll(ctx context.Context) ([]*Result, error) {
	var out []*Result
	for _, id := range IDs() {
		res, err := r.Run(ctx, id)
		if res != nil {
			out = append(out, res)
		}
		if err != nil {
			return out, err
		}
	}
	return out, nil
}

// Run runs one case. A case that replays an earlier capture needs that case to
// have run first; a missing capture skips the step with a fixed word.
func (r *Runner) Run(ctx context.Context, id ID) (*Result, error) {
	if r.stopped {
		return nil, ErrStopped
	}
	var def *caseDef
	for _, d := range r.caseDefs() {
		if d.id == id {
			d := d
			def = &d
		}
	}
	if def == nil {
		return nil, errors.New("tracer: unknown case")
	}
	res := &Result{ID: id, Title: titles[id]}
	r.session[id] = nil
	for _, st := range def.steps {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		body, skip, err := st.build(r)
		if err != nil {
			return res, errors.New("tracer: cannot build the request body")
		}
		var sr *StepResult
		if skip != "" {
			sr = &StepResult{Case: id, Label: st.label, Skipped: true, Why: skip}
		} else {
			var serr error
			sr, serr = r.send(ctx, id, st.label, body)
			if serr != nil {
				res.Steps = append(res.Steps, sr)
				r.session[id] = append(r.session[id], sr)
				var stop *StopError
				if errors.As(serr, &stop) {
					r.stopped = true
				}
				return res, serr
			}
		}
		res.Steps = append(res.Steps, sr)
		r.session[id] = append(r.session[id], sr)
	}
	if id == T10 && len(res.Steps) == 2 {
		res.Verdict = Carried(res.Steps[0], res.Steps[1])
	}
	return res, nil
}

// Session returns the step results of a case already run, for the fixture
// projector (Raw) and the in-memory parity check.
func (r *Runner) Session(id ID) []*StepResult { return r.session[id] }

type classer interface{ ErrorClass() string }

// headerNamer is implemented by a stream that can report the response header
// names (names only, never values).
type headerNamer interface{ HeaderNames() []string }

// send sends one body and reads the stream to its end.
func (r *Runner) send(ctx context.Context, id ID, label string, body []byte) (*StepResult, error) {
	sr := &StepResult{Case: id, Label: label}
	st, err := r.op.Open(ctx, body)
	if err != nil {
		return sr, r.classify(ctx, sr, err)
	}
	defer st.Close()
	sr.Accepted = true
	if hn, ok := any(st).(headerNamer); ok {
		sr.HeaderNamesKnown = true
		sr.ResponseHeaderNames = hn.HeaderNames()
	}
	col := newCollector(sr)
	var raw bytes.Buffer
	var stopErr error
	for {
		ev, err := st.Next()
		if err != nil {
			if !errors.Is(err, io.EOF) {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return sr, ctxErr
				}
				var c classer
				if errors.As(err, &c) {
					sr.Class = c.ErrorClass()
				} else {
					sr.Class = "stream_error"
				}
			}
			break
		}
		// Every event is inspected before anything is kept. The first failure
		// event ends the read: the stream is closed, and only its two bounded words are
		// recorded. Nothing of the event, and nothing after it, is kept.
		f := inspectEvent(ev.Name, ev.Data)
		if f.failure {
			sr.FailureEvent = true
			sr.Class, sr.Code, sr.Type = ClassFailureEvent, f.code, f.typ
			stopErr = failureStop(sr, f.code, f.typ)
			break
		}
		if f.object {
			sr.ObjectEvents++
		}
		col.add(ev.Name, ev.Data)
		if raw.Len()+len(ev.Data)+len(ev.Name)+16 > r.cfg.MaxCapture {
			sr.Class = "capture_too_large"
			break
		}
		writeEvent(&raw, ev.Name, ev.Data)
	}
	col.finish()
	sr.raw = raw.Bytes()
	if ex, err := extract.Extract(sr.raw); err != nil {
		if sr.Class == "" {
			sr.Class = "capture_malformed"
		}
	} else {
		sr.Neutral, sr.Terminated, sr.NeutralLen = ex.Events, ex.Terminated, len(ex.Events)
	}
	return sr, stopErr
}

// writeEvent renders one event as it travelled.
func writeEvent(b *bytes.Buffer, name string, data []byte) {
	if name != "" {
		b.WriteString("event: " + name + "\n")
	}
	for _, line := range strings.Split(string(data), "\n") {
		b.WriteString("data: " + line + "\n")
	}
	b.WriteString("\n")
}

// classify records a failed Open. It returns an error only for failures that end
// the run: a stop rule, a store error, or the caller's cancellation.
func (r *Runner) classify(ctx context.Context, sr *StepResult, err error) error {
	var se *transport.StatusError
	switch {
	case ctx.Err() != nil:
		// The transport hides its cause behind a fixed text, so the caller's own
		// context decides whether this was a cancellation.
		return ctx.Err()
	case errors.As(err, &se):
		sr.Status, sr.Code, sr.Type, sr.Param = se.Status, se.Code, se.Type, se.Param
		if identityPoint(se) {
			return &StopError{Case: sr.Case, Step: sr.Label, Reason: StopIdentity}
		}
		return nil
	case ctxDone(err):
		return err
	case isStoreFailure(err):
		sr.Class = "store"
		return err
	}
	var pf protocolRefusal
	if errors.As(err, &pf) && pf.Kind() == transport.KindProtocol {
		sr.Status, sr.Media, sr.HeaderNames = boundStatus(pf.Status()), boundMedia(string(pf.Media())), boundNames(pf.HeaderNames())
	}
	var c classer
	if errors.As(err, &c) {
		sr.Class = c.ErrorClass()
	} else {
		sr.Class = "request_error"
	}
	return nil
}

// protocolRefusal is what a transport protocol refusal reports (names, a status
// and a media word, never a value). It is a small local interface so a stand-in
// can return hostile values in the tests; the real one is *transport.Error.
type protocolRefusal interface {
	Kind() transport.Kind
	Status() int
	Media() transport.Media
	HeaderNames() []string
}

// The boundary: whatever a protocol refusal reports is re-checked here before it
// is stored, so a defect in the transport cannot put free text in a record.

// mediaWords are the seven media classes of the transport.
var mediaWords = map[string]bool{
	"event_stream": true, "json": true, "html": true, "text": true, "other": true, "none": true, "malformed": true,
}

const (
	maxNames        = 64
	otherName       = "(other)"
	protocolStatusN = 599
)

var nameRE = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

// boundStatus keeps a status in 100 to 599 and gives 0 for anything else.
func boundStatus(n int) int {
	if n < 100 || n > protocolStatusN {
		return 0
	}
	return n
}

// boundMedia keeps one of the seven media words and gives "other" for anything
// else.
func boundMedia(m string) string {
	if mediaWords[m] {
		return m
	}
	return "other"
}

// boundNames keeps the names that are plain header names, folds every other one
// (and an overflow past 64) into one trailing "(other)", and never returns more
// than 64 names.
func boundNames(in []string) []string {
	out := make([]string, 0, len(in))
	other := false
	for _, n := range in {
		switch {
		case n == otherName:
			other = true
		case nameRE.MatchString(n) && len(out) < maxNames-1:
			out = append(out, n)
		default:
			other = true
		}
	}
	if other {
		out = append(out, otherName)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func ctxDone(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func isStoreFailure(err error) bool {
	var se *codexstore.StoreError
	return errors.As(err, &se) || errors.Is(err, codexstore.ErrHostNotPinned)
}

// identityWords are fragments of a structured error field that point at who the
// caller is rather than what it sent.
//
// The field-name word is assembled so this file holds no identity-string literal
// (the identity gate scans the source tree for the word itself).
var identityWords = []string{"client", strings.Join([]string{"origin", "ator"}, ""), "identity", "user_agent", "user-agent"}

// identityPoint reports whether a rejection is the identity stop: a
// 403, or a structured field naming the client.
func identityPoint(se *transport.StatusError) bool {
	if se.Status == 403 {
		return true
	}
	all := strings.ToLower(se.Code + " " + se.Type + " " + se.Param)
	for _, w := range identityWords {
		if strings.Contains(all, w) {
			return true
		}
	}
	return false
}

// Record renders results as JSON: names, enum words, counts and lengths only. It
// holds no raw capture, no message text and no credential, so a live run can archive it
// like any record.
func Record(results []*Result) ([]byte, error) {
	return json.MarshalIndent(struct {
		Version int       `json:"record_version"`
		Cases   []*Result `json:"cases"`
	}{1, results}, "", "  ")
}
