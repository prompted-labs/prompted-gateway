package tools

import (
	"fmt"
	"sync/atomic"

	"github.com/prompted-labs/prompted-gateway/internal/envelope"
)

// ToolChoice is the Anthropic `tool_choice` field. Type is one of auto, any,
// tool, none; Name is set only for the forced-named-tool form (type: "tool").
type ToolChoice struct {
	Type string `json:"type"`
	Name string `json:"name,omitempty"`
}

// Tool-choice type values.
const (
	ChoiceAuto = "auto"
	ChoiceAny  = "any"
	ChoiceTool = "tool"
	ChoiceNone = "none"
)

// ValidateToolChoiceThinking enforces the Anthropic rule that, with
// thinking enabled, only tool_choice auto or none are legal; any or a named tool
// must error. This is model-level behavior Anthropic itself 400s on, so the
// gateway reproduces it rather than silently "fixing" it by downgrading the
// choice — a silent downgrade would change request semantics the client relies
// on. It returns a typed *envelope.APIError (invalid_request_error → 400) that
// the shared envelope renders; nil when the combination is legal.
//
// tc may be nil (no tool_choice supplied), which is always legal.
func ValidateToolChoiceThinking(tc *ToolChoice, thinkingEnabled bool) error {
	if tc == nil || !thinkingEnabled {
		return nil
	}
	switch tc.Type {
	case ChoiceAny, ChoiceTool:
		return envelope.NewAPIError(
			envelope.ErrorInvalidRequest,
			fmt.Sprintf("tool_choice type %q is not allowed when thinking is enabled; only \"auto\" or \"none\" are permitted", tc.Type),
		)
	default:
		return nil
	}
}

// Nudge is the result of deriving a best-effort forced-tool directive.
//
// Probabilistic is ALWAYS true when a directive applies: the directive is a
// system-prompt nudge, not an enforcement mechanism. Neither upstream offers
// a way to force a specific tool call, so forcing cannot be guaranteed — it can
// only be encouraged, and measured with ComplianceMeter. This field, and the
// honest wording of Directive, exist so no layer downstream can mistake the nudge
// for a hard guarantee.
type Nudge struct {
	// Directive is the system-prompt text to append. Empty when Applies is false.
	Directive string
	// Applies is true only for the forcing choices (any / named tool).
	Applies bool
	// Probabilistic is always true when Applies is true — a nudge is never a
	// guarantee. It is a field, not a constant, so tests and callers read the
	// honesty invariant off the value itself.
	Probabilistic bool
}

// ForcedToolNudge derives a best-effort system-prompt directive for a forcing
// tool_choice. For type "tool" it names the required tool; for type "any"
// it asks for some tool. For auto/none (or nil) no directive applies.
//
// The returned directive is deliberately worded as an instruction to the model,
// which the model may or may not honor — it is NOT a wire-level constraint. This
// is the honest best-effort delivery of a capability the upstream cannot truly
// force. The request path does not call this function yet. The honor rate can be
// measured with ComplianceMeter and is never assumed.
func ForcedToolNudge(tc *ToolChoice) Nudge {
	if tc == nil {
		return Nudge{}
	}
	switch tc.Type {
	case ChoiceTool:
		name := tc.Name
		if name == "" {
			// A named-tool choice with no name is malformed for forcing; degrade
			// to the generic "use a tool" nudge rather than emitting an empty one.
			return Nudge{
				Directive:     "You must respond by calling one of the available tools. Do not answer in prose.",
				Applies:       true,
				Probabilistic: true,
			}
		}
		return Nudge{
			Directive:     fmt.Sprintf("You must respond by calling the %q tool. Do not answer in prose; invoke %q.", name, name),
			Applies:       true,
			Probabilistic: true,
		}
	case ChoiceAny:
		return Nudge{
			Directive:     "You must respond by calling one of the available tools. Do not answer in prose.",
			Applies:       true,
			Probabilistic: true,
		}
	default:
		return Nudge{}
	}
}

// ComplianceMeter measures the honor rate of the forced-tool nudge. Because
// forcing is best-effort (see Nudge), the honest way to characterize it is to
// record how often a nudged request actually produced a tool call and report
// that rate, so the limitation is disclosed with real numbers. Nothing outside
// tests records into a meter yet.
//
// Usage: call RecordAttempt when a forcing nudge is applied to a request, and
// RecordOutcome(true/false) once the response is known (true if it contained the
// forced tool call). Snapshot reports the measured rate. It is safe for
// concurrent use.
type ComplianceMeter struct {
	attempts atomic.Int64
	complied atomic.Int64
}

// RecordAttempt records that a forcing nudge was applied to a request.
func (m *ComplianceMeter) RecordAttempt() {
	m.attempts.Add(1)
}

// RecordOutcome records whether a nudged request actually produced the forced
// tool call. Call it once per attempt.
func (m *ComplianceMeter) RecordOutcome(complied bool) {
	if complied {
		m.complied.Add(1)
	}
}

// ComplianceStats is a point-in-time reading of the nudge's measured honor rate.
// Rate is complied/attempts, or 0 when no attempts have been recorded. It is the
// honest, disclosable compliance figure — never presented as a guarantee.
type ComplianceStats struct {
	Attempts int64
	Complied int64
	Rate     float64
}

// Snapshot reports the measured compliance so far.
func (m *ComplianceMeter) Snapshot() ComplianceStats {
	a := m.attempts.Load()
	c := m.complied.Load()
	var rate float64
	if a > 0 {
		rate = float64(c) / float64(a)
	}
	return ComplianceStats{Attempts: a, Complied: c, Rate: rate}
}
