package thinking

import (
	"encoding/json"
	"testing"
)

func TestParseNeutral(t *testing.T) {
	ok := map[string]string{
		`{"type":"enabled","budget_tokens":1024}`: TypeEnabled,
		`{"type":"adaptive"}`:                     TypeAdaptive,
		`{"type":"disabled"}`:                     TypeDisabled,
	}
	for in, want := range ok {
		c, err := ParseNeutral(json.RawMessage(in))
		if err != nil || c == nil || c.Type != want {
			t.Errorf("ParseNeutral(%s) = %+v, %v", in, c, err)
		}
	}
	c, _ := ParseNeutral(json.RawMessage(`{"type":"enabled","budget_tokens":2048}`))
	if c.BudgetTokens == nil || *c.BudgetTokens != 2048 || !c.Enabled() {
		t.Errorf("budget lost: %+v", c)
	}
	if c, err := ParseNeutral(nil); c != nil || err != nil {
		t.Errorf("absent must be (nil, nil), got %+v %v", c, err)
	}
	if c, err := ParseNeutral(json.RawMessage(`null`)); c != nil || err != nil {
		t.Errorf("null must be (nil, nil), got %+v %v", c, err)
	}
	for _, bad := range []string{`{}`, `{"type":"x"}`, `{"type":"enabled","budget_tokens":10}`, `{"type":"enabled"}`, `[1]`} {
		if c, err := ParseNeutral(json.RawMessage(bad)); err == nil || c != nil {
			t.Errorf("ParseNeutral(%s) accepted: %+v", bad, c)
		}
	}
	var nilCfg *NeutralConfig
	if nilCfg.Enabled() {
		t.Error("nil config must not be enabled")
	}
}
