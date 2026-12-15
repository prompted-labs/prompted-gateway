package thinking

import (
	"encoding/json"
	"fmt"

	"github.com/prompted-labs/prompted-gateway/internal/envelope"
)

// The three Anthropic thinking.type values. "enabled" additionally requires
// budget_tokens at least minEnabledBudget; "adaptive" lets the model decide
// depth; "disabled" turns thinking off.
const (
	TypeEnabled  = "enabled"
	TypeDisabled = "disabled"
	TypeAdaptive = "adaptive"

	// minEnabledBudget is Anthropic's documented floor for thinking.type="enabled"
	// (budget_tokens at least 1024). Below it, real Anthropic 400s; the gateway
	// validates the same shape so a malformed request never reaches an upstream.
	minEnabledBudget = 1024
)

// Config is the subset of the Anthropic `thinking` request parameter this package
// interprets. It is the request-side input only; nothing here ever becomes a
// response content block. Callers unmarshal the raw thinking object into a Config
// (see ParseConfig) before validating.
type Config struct {
	// Type is the thinking mode: "enabled" | "disabled" | "adaptive". An empty
	// Type with an otherwise-present object is treated as a malformed request.
	Type string `json:"type"`
	// BudgetTokens is the optional depth budget.
	BudgetTokens int `json:"budget_tokens"`
	// Display mirrors Anthropic's "summarized" | "omitted" field. It is accepted
	// for shape-compatibility.
	Display string `json:"display"`
}

// ParseConfig unmarshals a raw Anthropic `thinking` object into a Config. A nil or
// empty raw value means thinking was not requested and yields (nil, nil). A
// structurally invalid object is reported as an invalid_request_error via the
// shared envelope seam.
func ParseConfig(raw json.RawMessage) (*Config, *envelope.APIError) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var cfg Config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, invalidRequest(fmt.Sprintf("thinking: invalid object: %s", err.Error()))
	}
	return &cfg, nil
}

// validate checks a thinking Config's shape and reports an invalid_request_error
// for a malformed one. It applies no model-family restriction. A nil Config
// (thinking not requested) is valid.
func validate(cfg *Config) *envelope.APIError {
	if cfg == nil {
		return nil
	}
	switch cfg.Type {
	case "":
		return invalidRequest("thinking.type: field required")
	case TypeDisabled:
		return nil
	case TypeAdaptive:
		return validateBudget(cfg.BudgetTokens, false)
	case TypeEnabled:
		return validateBudget(cfg.BudgetTokens, true)
	default:
		return invalidRequest(fmt.Sprintf(
			"thinking.type: must be one of %q, %q, %q", TypeEnabled, TypeDisabled, TypeAdaptive))
	}
}

// validateBudget enforces the budget_tokens shape. A negative budget is always
// invalid. When requireMin is set (thinking.type="enabled"), budget_tokens must be
// at least minEnabledBudget, matching Anthropic's own floor. For adaptive,
// budget_tokens is an optional hint and any non-negative value is accepted.
func validateBudget(budget int, requireMin bool) *envelope.APIError {
	if budget < 0 {
		return invalidRequest(fmt.Sprintf("thinking.budget_tokens: must be a non-negative integer, got %d", budget))
	}
	if requireMin && budget < minEnabledBudget {
		return invalidRequest(fmt.Sprintf(
			"thinking.budget_tokens: must be at least %d when thinking.type is %q, got %d",
			minEnabledBudget, TypeEnabled, budget))
	}
	return nil
}

// invalidRequest builds an invalid_request_error carrying the verbatim message,
// routed through the shared envelope taxonomy so every error path renders
// identically. The message is never re-worded downstream.
func invalidRequest(message string) *envelope.APIError {
	return envelope.NewAPIError(envelope.ErrorInvalidRequest, message)
}
