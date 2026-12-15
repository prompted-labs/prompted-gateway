package tracer

import (
	"bytes"
	"encoding/json"
	"regexp"

	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/transport"
)

// An in-stream failure event: a 200 reply can carry the refusal inside its stream.
// This file reads exactly two bounded words from such an event and decides what
// kind of failure it is; it never holds the message.
//
// What is read, and where:
//   - an event is a failure event when its event-line name OR the "type" string of its
//     data JSON is exactly "error" or "response.failed" (a closed two-word set);
//   - for "error": code is the top-level "code" when that is a JSON string (even if the
//     charset check then empties it, with no fall-through), else "error.code" when that
//     is a string; type is "error.type" only (the top-level "type" is the event's own
//     name and is never the error type);
//   - for "response.failed": "response.error.code" and "response.error.type";
//   - a value that is not a JSON string is dropped, never coerced; each kept value must
//     match failureWordRE or it becomes empty; data above failureDataMax is not parsed
//     (the event-line name alone decides, and both words are empty).
//
// The decoders below name only the fields on those paths. The message and the param
// are never named, so they are never decoded into a field (a source gate checks this).

// ClassFailureEvent is the class word for a ping or step whose stream carried a
// failure event. ClassNoObject is the protocol class word, used as text for a
// ping whose events all had data that is not a JSON object; it is not a typed
// transport refusal and it sends no ping body B.
const (
	ClassFailureEvent = "stream_error_event"
	ClassNoObject     = "upstream_protocol"
)

// StopRateLimited is the Reason of a StopError raised by an in-stream rate or quota
// word. It is the same rate_limited word a rate stop always ends as.
const StopRateLimited = "rate_limited"

// failureDataMax is the largest event data that is parsed for a failure test.
const failureDataMax = 64 << 10

// failureModelRefused is the one code that is the refusal of the model id itself.
const failureModelRefused = "model_not_found"

// failureNames is the closed set of failure event names. response.incomplete is not
// in it.
var failureNames = [...]string{"error", "response.failed"}

// failureWordRE bounds a kept word.
var failureWordRE = regexp.MustCompile(`^[a-z0-9_.-]{1,64}$`)

// failureRateCode are the rate and quota code words matched on the code, exact.
var failureRateCode = [...]string{
	"rate_limit_exceeded", "slow_down",
	"insufficient_quota", "credit_balance_exhausted", "usage_not_included", "budget_reached",
	"api_key_spend_limit_exceeded", "project_spend_limit_exceeded", "organization_spend_limit_exceeded",
}

// failureRateEither are the two defensive words matched on the code or the type
// (the HTTP path keys them on the type). They only ever stop the run earlier.
var failureRateEither = [...]string{"usage_limit_reached", "route_rate_limit_exceeded"}

// failureAuthCode are the four auth-denial code words that end the run under the
// identity word.
var failureAuthCode = [...]string{"runtime_assertion_invalid", "runtime_instance_paused", "runtime_instance_revoked", "invalid_agent_instance_assertion"}

// failEnv is the event's data envelope: the four fields on the paths above, each read
// as raw JSON so a value of another type is dropped rather than coerced.
type failEnv struct {
	Type     json.RawMessage `json:"type"`
	Code     json.RawMessage `json:"code"`
	Error    json.RawMessage `json:"error"`
	Response json.RawMessage `json:"response"`
}

// failErr is an error object.
type failErr struct {
	Code json.RawMessage `json:"code"`
	Type json.RawMessage `json:"type"`
}

// failResp is the response object of a response.failed event.
type failResp struct {
	Error json.RawMessage `json:"error"`
}

// failView is what one event showed.
type failView struct {
	failure bool   // the event is a failure event
	object  bool   // the event's data is a JSON object within the bound
	code    string // bounded code word, "" when absent or refused
	typ     string // bounded type word, "" when absent or refused
}

// isFailureName reports whether s is one of the two failure event names.
func isFailureName(s string) bool {
	for _, n := range failureNames {
		if s == n {
			return true
		}
	}
	return false
}

// rawString returns the value of a raw JSON string, and false for anything else
// (absent, null, number, object, array).
func rawString(raw json.RawMessage) (string, bool) {
	b := bytes.TrimSpace(raw)
	if len(b) == 0 || b[0] != '"' {
		return "", false
	}
	var s string
	if json.Unmarshal(b, &s) != nil {
		return "", false
	}
	return s, true
}

// failureWord keeps s only when it is a plain bounded word.
func failureWord(s string) string {
	if failureWordRE.MatchString(s) {
		return s
	}
	return ""
}

// failureObj decodes a raw JSON object into v; it reports false for anything that is
// not an object.
func failureObj(raw json.RawMessage, v any) bool {
	b := bytes.TrimSpace(raw)
	return len(b) > 0 && b[0] == '{' && json.Unmarshal(b, v) == nil
}

// inspectEvent reads one event. It parses the data only when it is within the bound;
// above it the event-line name alone decides and both words stay empty.
func inspectEvent(name string, data []byte) failView {
	var v failView
	var env failEnv
	parsed := false
	if len(data) <= failureDataMax {
		parsed = failureObj(data, &env)
		v.object = parsed
	}
	dataType := ""
	if parsed {
		dataType, _ = rawString(env.Type)
	}
	if !(isFailureName(name) || isFailureName(dataType)) {
		return v
	}
	v.failure = true
	if !parsed {
		return v
	}
	kind := dataType
	if isFailureName(name) {
		kind = name
	}
	var er failErr
	switch kind {
	case "error":
		if s, ok := rawString(env.Code); ok {
			v.code = failureWord(s)
			if failureObj(env.Error, &er) {
				v.typ = failureTypeOf(er)
			}
			break
		}
		if failureObj(env.Error, &er) {
			if s, ok := rawString(er.Code); ok {
				v.code = failureWord(s)
			}
			v.typ = failureTypeOf(er)
		}
	case "response.failed":
		var resp failResp
		if failureObj(env.Response, &resp) && failureObj(resp.Error, &er) {
			if s, ok := rawString(er.Code); ok {
				v.code = failureWord(s)
			}
			v.typ = failureTypeOf(er)
		}
	}
	return v
}

// failureTypeOf is the bounded type word of an error object.
func failureTypeOf(er failErr) string {
	if s, ok := rawString(er.Type); ok {
		return failureWord(s)
	}
	return ""
}

// FailureKind is what an in-stream failure means for the run.
type FailureKind int

const (
	// FailureOther is any failure with no recognised word: an ordinary counted failure.
	FailureOther FailureKind = iota
	// FailureIdentity stops the run under the identity word.
	FailureIdentity
	// FailureRate stops the run under the rate_limited word, at once.
	FailureRate
	// FailureModelRefused is the refusal of the model id: recorded, not counted.
	FailureModelRefused
)

// ClassifyFailure decides the kind of a failure event from its two bounded words, in
// this order: identity first (the same identityPoint that classifies an HTTP
// error, with its status test not applicable, then the four auth-denial words), then
// the rate and quota words, then the model refusal, then everything else.
func ClassifyFailure(code, typ string) FailureKind {
	if identityPoint(&transport.StatusError{Code: code, Type: typ}) || failureIn(failureAuthCode[:], code) {
		return FailureIdentity
	}
	if failureIn(failureRateCode[:], code) || failureIn(failureRateEither[:], code) || failureIn(failureRateEither[:], typ) {
		return FailureRate
	}
	if code == failureModelRefused {
		return FailureModelRefused
	}
	return FailureOther
}

// failureIn reports whether s is exactly one of list.
func failureIn(list []string, s string) bool {
	for _, w := range list {
		if s == w {
			return true
		}
	}
	return false
}

// failureStop is the error a failure event raises in the tracer: a StopError for an
// identity or a rate word, nothing for any other kind (the live runner counts those).
func failureStop(sr *StepResult, code, typ string) error {
	switch ClassifyFailure(code, typ) {
	case FailureIdentity:
		return &StopError{Case: sr.Case, Step: sr.Label, Reason: StopIdentity}
	case FailureRate:
		return &StopError{Case: sr.Case, Step: sr.Label, Reason: StopRateLimited}
	}
	return nil
}
