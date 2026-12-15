package transport

import (
	"encoding/json"
	"errors"
	"regexp"
	"strconv"
	"strings"
)

// Kind classifies a transport failure. The set is closed. Each kind has one
// fixed error text and one closed error_class value; none carries a URL, an
// address, a Go error string, a header value or any upstream text.
type Kind uint8

// The kinds.
const (
	KindInternal    Kind = iota + 1 // the request could not be built (a defect)
	KindUnreachable                 // no connection: dial, DNS, TLS, or the 10 s connect timeout
	KindTimeout                     // first-event, idle or total timer fired
	KindTruncated                   // the connection dropped while reading the stream
	KindCap                         // a size cap was hit
	KindProtocol                    // a response shape the transport does not accept
)

// Timer names which timer fired for a KindTimeout error, as a fixed token.
type Timer string

// The timers. Connect timeouts are KindUnreachable, not these.
const (
	TimerNone       Timer = ""
	TimerFirstEvent Timer = "first_event"
	TimerIdle       Timer = "idle"
	TimerTotal      Timer = "total"
)

// Cap names which size cap was hit for a KindCap error, as a fixed token.
type Cap string

// The caps.
const (
	CapNone   Cap = ""
	CapLine   Cap = "line"
	CapEvent  Cap = "event"
	CapStream Cap = "stream"
)

// Error is a transport-originated failure. Its text is fixed per kind. The
// status, media and names fields are set only by the protocol constructor
// (newProtocolError) and are zero for every other kind; they are reached only
// through the accessors and never through Error().
type Error struct {
	kind   Kind
	timer  Timer
	cap    Cap
	status int
	media  Media
	names  []string
}

var kindText = map[Kind]string{
	KindInternal:    "chatgpt transport: internal error",
	KindUnreachable: "chatgpt transport: upstream is not reachable",
	KindTimeout:     "chatgpt transport: upstream timed out",
	KindTruncated:   "chatgpt transport: stream was cut off",
	KindCap:         "chatgpt transport: a size cap was exceeded",
	KindProtocol:    "chatgpt transport: unexpected response",
}

var kindClass = map[Kind]string{
	KindInternal:    "internal",
	KindUnreachable: "upstream_unreachable",
	KindTimeout:     "upstream_timeout",
	KindTruncated:   "upstream_truncated",
	KindCap:         "cap_exceeded",
	KindProtocol:    "upstream_protocol",
}

func newError(k Kind) *Error { return &Error{kind: k} }

// Error returns the fixed text for the kind.
func (e *Error) Error() string { return kindText[e.kind] }

// Kind returns the failure kind.
func (e *Error) Kind() Kind { return e.kind }

// Timer returns which timer fired (KindTimeout only).
func (e *Error) Timer() Timer { return e.timer }

// Cap returns which cap was hit (KindCap only).
func (e *Error) Cap() Cap { return e.cap }

// Status returns the HTTP status of a protocol refusal, or 0 when the status was
// not in 100 to 599 and for every other kind. It is evidence for a human reader,
// never an input to a decision.
func (e *Error) Status() int { return e.status }

// Media returns the closed media class of a protocol refusal's Content-Type
// (one of the seven Media constants), or "" for every other kind.
func (e *Error) Media() Media { return e.media }

// HeaderNames returns the response header names of a protocol refusal, sorted,
// canonical and bounded (names only, never a value), or nil for every other kind.
// The slice is a copy.
func (e *Error) HeaderNames() []string { return append([]string(nil), e.names...) }

// ErrorClass returns the closed error_class value. It makes *Error a
// stream.TypedError.
func (e *Error) ErrorClass() string { return kindClass[e.kind] }

// UpstreamErrorCode is always empty: a transport failure has no structured
// upstream code.
func (*Error) UpstreamErrorCode() string { return "" }

// ErrClosed is returned by Stream.Next after the stream was closed by its owner.
var ErrClosed = errors.New("chatgpt transport: stream closed")

// StatusError is a non-success HTTP status. It carries the status and the only
// structured fields a mapping may key on (status, code, type, param), each
// charset-checked and length-bounded; the message text of the upstream body is
// never kept.
type StatusError struct {
	// Status is the HTTP status (400-599, never 401: Store.Do consumes it).
	Status int
	// Code, Type and Param are the upstream's structured error fields, or "" when
	// absent, not a string, or outside their charset.
	Code, Type, Param string
	// RetryAfterSeconds is the Retry-After header as whole seconds, or 0 when
	// absent or not a plain non-negative integer.
	RetryAfterSeconds int
}

// Error returns fixed text: no status, no field value.
func (*StatusError) Error() string { return "chatgpt transport: upstream returned an error status" }

// ErrorClass is not defined here on purpose: the closed table and its row
// selection belong to the error-mapping layer. UpstreamErrorCode returns the
// structured code.
func (e *StatusError) UpstreamErrorCode() string { return e.Code }

var (
	// codeRE is the rule for a structured code (and the type, same alphabet).
	codeRE = regexp.MustCompile(`^[a-z0-9_.-]{1,64}$`)
	// paramRE allows the index brackets a request path carries ("input[3]").
	paramRE = regexp.MustCompile(`^[A-Za-z0-9_.\[\]-]{1,128}$`)
)

// errorBody is the one tolerant shape read out of an error body. Only the three
// structured fields are decoded; the message field is not even named, so it is
// never held.
type errorBody struct {
	Error struct {
		Code  json.RawMessage `json:"code"`
		Type  json.RawMessage `json:"type"`
		Param json.RawMessage `json:"param"`
	} `json:"error"`
}

// parseStatusError builds a StatusError from the status, the (bounded) body and
// the Retry-After header value. A body that is not the expected JSON yields a
// StatusError with empty fields.
func parseStatusError(status int, body []byte, retryAfter string) *StatusError {
	se := &StatusError{Status: status, RetryAfterSeconds: parseRetryAfter(retryAfter)}
	var b errorBody
	if json.Unmarshal(body, &b) != nil {
		return se
	}
	se.Code = checkedField(b.Error.Code, codeRE)
	se.Type = checkedField(b.Error.Type, codeRE)
	se.Param = checkedField(b.Error.Param, paramRE)
	return se
}

// checkedField returns the JSON string in raw when it matches re, else "".
func checkedField(raw json.RawMessage, re *regexp.Regexp) string {
	if len(raw) == 0 || raw[0] != '"' {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) != nil || !re.MatchString(s) {
		return ""
	}
	return s
}

// maxRetryAfter keeps the integer far from overflow; values above it are sent
// as-is anyway, so the exact figure is not load-bearing.
const maxRetryAfter = 1 << 30

// parseRetryAfter reads a delta-seconds Retry-After. An HTTP-date form, a sign,
// a fraction or anything else is not usable and gives 0, the same as an absent
// header.
func parseRetryAfter(v string) int {
	v = strings.TrimSpace(v)
	if v == "" || len(v) > 10 {
		return 0
	}
	for i := 0; i < len(v); i++ {
		if v[i] < '0' || v[i] > '9' {
			return 0
		}
	}
	n, err := strconv.Atoi(v)
	if err != nil || n > maxRetryAfter {
		return 0
	}
	return n
}
