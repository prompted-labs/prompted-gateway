package thinking

import (
	"encoding/json"

	"github.com/prompted-labs/prompted-gateway/internal/envelope"
)

// NeutralConfig is the validated, upstream-neutral reading of the request's
// `thinking` object (neutral thinking-config parse and validation).
// It carries only what the client asked for; how an upstream honours it is the
// adapter's business. It never carries a block or a signature.
type NeutralConfig struct {
	// Type is TypeEnabled, TypeDisabled or TypeAdaptive.
	Type string
	// BudgetTokens is the client's budget when it sent one.
	BudgetTokens *int
	// Display is "summarized", "omitted" or empty.
	Display string
}

// Enabled reports whether the client asked for thinking.
func (c *NeutralConfig) Enabled() bool {
	return c != nil && (c.Type == TypeEnabled || c.Type == TypeAdaptive)
}

// ParseNeutral validates a raw `thinking` object (type required and one of the
// three values, budget_tokens non-negative, at least 1024 when enabled) with no
// model-family restriction: Claude model names are not part of this gateway's
// routing. A nil, empty or null value yields (nil, nil). The error is a typed
// invalid_request_error carrying the verbatim message.
func ParseNeutral(raw json.RawMessage) (*NeutralConfig, *envelope.APIError) {
	cfg, perr := ParseConfig(raw)
	if perr != nil || cfg == nil {
		return nil, perr
	}
	if verr := validate(cfg); verr != nil {
		return nil, verr
	}
	out := &NeutralConfig{Type: cfg.Type, Display: cfg.Display}
	var probe struct {
		Budget *int `json:"budget_tokens"`
	}
	if err := json.Unmarshal(raw, &probe); err == nil && probe.Budget != nil {
		b := *probe.Budget
		out.BudgetTokens = &b
	}
	return out, nil
}
