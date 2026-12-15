package thinking

import (
	"encoding/json"
	"testing"

	"github.com/prompted-labs/prompted-gateway/internal/envelope"
)

// TestValidate_BudgetValidation covers the budget check: an invalid budget_tokens shape must be
// an invalid_request_error via the envelope seam.
func TestValidate_BudgetValidation(t *testing.T) {
	cases := []struct {
		name    string
		cfg     Config
		wantErr bool
	}{
		{"enabled below Anthropic floor", Config{Type: TypeEnabled, BudgetTokens: 500}, true},
		{"enabled at floor ok", Config{Type: TypeEnabled, BudgetTokens: 1024}, false},
		{"enabled missing budget", Config{Type: TypeEnabled, BudgetTokens: 0}, true},
		{"negative budget (adaptive)", Config{Type: TypeAdaptive, BudgetTokens: -5}, true},
		{"negative budget (enabled)", Config{Type: TypeEnabled, BudgetTokens: -1}, true},
		{"adaptive small budget ok", Config{Type: TypeAdaptive, BudgetTokens: 100}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			apiErr := validate(&c.cfg)
			if c.wantErr && apiErr == nil {
				t.Fatal("expected invalid_request_error, got nil")
			}
			if !c.wantErr && apiErr != nil {
				t.Fatalf("unexpected error: %v", apiErr)
			}
			if apiErr != nil && apiErr.ErrType != envelope.ErrorInvalidRequest {
				t.Errorf("error type = %q, want invalid_request_error", apiErr.ErrType)
			}
		})
	}
}

// TestValidate_DisabledAndAbsent covers the no-op paths: disabled thinking and an
// absent thinking config both validate without error.
func TestValidate_DisabledAndAbsent(t *testing.T) {
	if apiErr := validate(&Config{Type: TypeDisabled}); apiErr != nil {
		t.Errorf("disabled: unexpected error %v", apiErr)
	}
	if apiErr := validate(nil); apiErr != nil {
		t.Errorf("nil config: unexpected error %v", apiErr)
	}
}

// TestValidate_UnknownAndEmptyType asserts malformed type values are rejected as
// invalid_request_error.
func TestValidate_UnknownAndEmptyType(t *testing.T) {
	for _, typ := range []string{"", "on", "extended", "ENABLED"} {
		apiErr := validate(&Config{Type: typ})
		if apiErr == nil {
			t.Errorf("type %q: expected invalid_request_error, got nil", typ)
			continue
		}
		if apiErr.ErrType != envelope.ErrorInvalidRequest {
			t.Errorf("type %q: error type = %q, want invalid_request_error", typ, apiErr.ErrType)
		}
	}
}

// TestParseConfig covers unmarshalling: absent/null → nil config (thinking not
// requested); a valid object → typed Config; a malformed object → error.
func TestParseConfig(t *testing.T) {
	t.Run("empty → nil", func(t *testing.T) {
		cfg, apiErr := ParseConfig(nil)
		if cfg != nil || apiErr != nil {
			t.Errorf("got (%v,%v), want (nil,nil)", cfg, apiErr)
		}
	})
	t.Run("null → nil", func(t *testing.T) {
		cfg, apiErr := ParseConfig(json.RawMessage(`null`))
		if cfg != nil || apiErr != nil {
			t.Errorf("got (%v,%v), want (nil,nil)", cfg, apiErr)
		}
	})
	t.Run("valid object", func(t *testing.T) {
		cfg, apiErr := ParseConfig(json.RawMessage(`{"type":"adaptive","budget_tokens":2048}`))
		if apiErr != nil {
			t.Fatalf("unexpected error: %v", apiErr)
		}
		if cfg == nil || cfg.Type != TypeAdaptive || cfg.BudgetTokens != 2048 {
			t.Errorf("parsed = %+v, want adaptive/2048", cfg)
		}
	})
	t.Run("malformed → invalid_request_error", func(t *testing.T) {
		_, apiErr := ParseConfig(json.RawMessage(`{"type":`))
		if apiErr == nil || apiErr.ErrType != envelope.ErrorInvalidRequest {
			t.Errorf("got %v, want invalid_request_error", apiErr)
		}
	})
}
