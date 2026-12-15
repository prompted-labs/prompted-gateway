package tools

import (
	"strings"
	"testing"

	"github.com/prompted-labs/prompted-gateway/internal/envelope"
)

// TestValidateToolChoiceThinking_Illegal is the core case: with thinking enabled,
// tool_choice "any" or a named "tool" must produce a typed invalid_request_error
// (which the envelope renders as HTTP 400), never a silent downgrade.
func TestValidateToolChoiceThinking_Illegal(t *testing.T) {
	cases := []*ToolChoice{
		{Type: ChoiceAny},
		{Type: ChoiceTool, Name: "get_weather"},
	}
	for _, tc := range cases {
		t.Run(tc.Type, func(t *testing.T) {
			err := ValidateToolChoiceThinking(tc, true)
			apiErr := asAPIError(t, err)
			if apiErr.ErrType != envelope.ErrorInvalidRequest {
				t.Errorf("error type = %q, want invalid_request_error", apiErr.ErrType)
			}
			if apiErr.ErrType.HTTPStatus() != 400 {
				t.Errorf("status = %d, want 400", apiErr.ErrType.HTTPStatus())
			}
		})
	}
}

// TestValidateToolChoiceThinking_Legal asserts the legal combinations pass: auto
// and none are always legal with thinking on, and any choice is legal when
// thinking is off (the gateway must not invent a restriction that isn't there).
func TestValidateToolChoiceThinking_Legal(t *testing.T) {
	t.Run("auto/none legal with thinking on", func(t *testing.T) {
		for _, tc := range []*ToolChoice{{Type: ChoiceAuto}, {Type: ChoiceNone}} {
			if err := ValidateToolChoiceThinking(tc, true); err != nil {
				t.Errorf("%s with thinking on should be legal, got %v", tc.Type, err)
			}
		}
	})
	t.Run("forcing legal with thinking off", func(t *testing.T) {
		for _, tc := range []*ToolChoice{{Type: ChoiceAny}, {Type: ChoiceTool, Name: "x"}} {
			if err := ValidateToolChoiceThinking(tc, false); err != nil {
				t.Errorf("%s with thinking off should be legal, got %v", tc.Type, err)
			}
		}
	})
	t.Run("nil tool_choice legal", func(t *testing.T) {
		if err := ValidateToolChoiceThinking(nil, true); err != nil {
			t.Errorf("nil tool_choice should be legal, got %v", err)
		}
	})
}

// TestForcedToolNudge_Probabilistic is the honesty guard: a forcing choice
// produces a nudge directive that is ALWAYS marked probabilistic — the code must
// never present forcing as a guarantee. This test fails if the nudge is ever
// emitted as non-probabilistic (i.e. claimed as enforced).
func TestForcedToolNudge_Probabilistic(t *testing.T) {
	t.Run("named tool nudge names the tool and is probabilistic", func(t *testing.T) {
		n := ForcedToolNudge(&ToolChoice{Type: ChoiceTool, Name: "get_weather"})
		if !n.Applies {
			t.Fatal("forcing a named tool should apply a nudge")
		}
		if !n.Probabilistic {
			t.Error("forced-tool nudge must be labeled probabilistic, never a guarantee")
		}
		if n.Directive == "" {
			t.Error("expected a non-empty directive")
		}
		// The directive must reference the specific tool it is nudging toward.
		if !strings.Contains(n.Directive, "get_weather") {
			t.Errorf("directive should name the forced tool: %q", n.Directive)
		}
	})

	t.Run("any nudge is probabilistic", func(t *testing.T) {
		n := ForcedToolNudge(&ToolChoice{Type: ChoiceAny})
		if !n.Applies || !n.Probabilistic {
			t.Errorf("any-forcing nudge must apply and be probabilistic, got %+v", n)
		}
	})
}

// TestForcedToolNudge_NotAppliedForNonForcing asserts auto/none/nil produce no
// nudge — the gateway only nudges when the client actually asked to force.
func TestForcedToolNudge_NotAppliedForNonForcing(t *testing.T) {
	for _, tc := range []*ToolChoice{nil, {Type: ChoiceAuto}, {Type: ChoiceNone}} {
		n := ForcedToolNudge(tc)
		if n.Applies {
			t.Errorf("non-forcing choice %v should not apply a nudge", tc)
		}
		if n.Directive != "" {
			t.Errorf("non-forcing choice %v should have no directive, got %q", tc, n.Directive)
		}
	}
}

// TestComplianceMeter measures the nudge's real honor rate — the disclosed
// observability hook that keeps forcing honest. It asserts the counters and rate
// track recorded attempts/outcomes and that an unused meter reports a clean zero
// (never a fabricated success rate).
func TestComplianceMeter(t *testing.T) {
	t.Run("empty meter reports honest zero, not a claimed rate", func(t *testing.T) {
		var m ComplianceMeter
		s := m.Snapshot()
		if s.Attempts != 0 || s.Complied != 0 || s.Rate != 0 {
			t.Errorf("empty meter = %+v, want all zero", s)
		}
	})

	t.Run("measures the actual rate", func(t *testing.T) {
		var m ComplianceMeter
		// 4 forcing attempts; the model actually honored 3.
		outcomes := []bool{true, false, true, true}
		for _, complied := range outcomes {
			m.RecordAttempt()
			m.RecordOutcome(complied)
		}
		s := m.Snapshot()
		if s.Attempts != 4 {
			t.Errorf("attempts = %d, want 4", s.Attempts)
		}
		if s.Complied != 3 {
			t.Errorf("complied = %d, want 3", s.Complied)
		}
		if s.Rate != 0.75 {
			t.Errorf("rate = %v, want 0.75", s.Rate)
		}
	})
}
