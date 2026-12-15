package models

import (
	"strings"

	"github.com/prompted-labs/prompted-gateway/internal/upstream"
)

// Outcome names which of the five resolution outcomes a request
// name produced. The numbers are stable: the request log records and counts them.
type Outcome int

const (
	// OutcomeInvalidName: step 0, the name failed validation (HTTP 400).
	OutcomeInvalidName Outcome = 0
	// OutcomeAlias: step 1, an exact alias match.
	OutcomeAlias Outcome = 1
	// OutcomeNative: step 2, <kind>/<model> with the kind in native.
	OutcomeNative Outcome = 2
	// OutcomeNativeOff: step 3, <kind>/<model> with a known kind not in native (404).
	OutcomeNativeOff Outcome = 3
	// OutcomeUnknown: step 4, anything else (404).
	OutcomeUnknown Outcome = 4
)

// String returns the logged spelling of o.
func (o Outcome) String() string {
	switch o {
	case OutcomeInvalidName:
		return "invalid_name"
	case OutcomeAlias:
		return "alias"
	case OutcomeNative:
		return "native"
	case OutcomeNativeOff:
		return "native_off"
	case OutcomeUnknown:
		return "unknown"
	}
	return ""
}

// Resolution is the result of Resolve. Route is meaningful only for
// OutcomeAlias and OutcomeNative; for the other outcomes it is the zero Route
// and the returned *upstream.Error carries the client message.
type Resolution struct {
	Outcome Outcome
	Route   upstream.Route
}

// Resolve maps a requested model name to the one (upstream, model) it is served
// on. It is a pure, total function of its two arguments: no I/O, no clock, no
// globals mutated, no prefix, family or case matching, and no default upstream.
// Outcomes 0, 3 and 4 return a typed error and make zero upstream calls.
//
// A nil table behaves as an empty table with no native kinds.
func Resolve(requested string, t *Table) (Resolution, *upstream.Error) {
	// 0. Name validation first; the name is never echoed.
	if requested == "" || len(requested) > MaxNameBytes || !printableASCII(requested) {
		return Resolution{Outcome: OutcomeInvalidName}, upstream.NewError(upstream.MsgModelNameInvalid)
	}
	// 1. Exact alias match.
	if a, ok := t.Lookup(requested); ok {
		return Resolution{Outcome: OutcomeAlias, Route: upstream.Route{
			Kind: a.Kind, Model: a.Model, Via: upstream.ViaAlias,
		}}, nil
	}
	// 2 and 3. The explicit native form <kind>/<model>.
	if kindPart, model, found := strings.Cut(requested, "/"); found && model != "" {
		if kind, known := upstream.ParseKind(kindPart); known {
			if t.NativeEnabled(kind) {
				return Resolution{Outcome: OutcomeNative, Route: upstream.Route{
					Kind: kind, Model: model, Via: upstream.ViaNative,
				}}, nil
			}
			id := upstream.MsgNativeOffOllama
			if kind == upstream.KindChatGPT {
				id = upstream.MsgNativeOffChatGPT
			}
			return Resolution{Outcome: OutcomeNativeOff}, upstream.NewError(id)
		}
	}
	// 4. Otherwise unknown; the requested name already passed step 0.
	return Resolution{Outcome: OutcomeUnknown}, upstream.NewError(upstream.MsgModelUnknown, requested)
}

// LogName renders a requested model name for a log line when it failed
// validation: ASCII-escaped (strconv.QuoteToASCII rules per rune, undecodable
// bytes as \xNN, no surrounding quotes) and cut to at most MaxNameBytes bytes,
// with a trailing "..." when cut.
func LogName(requested string) string { return escapeTrunc(requested, MaxNameBytes) }
