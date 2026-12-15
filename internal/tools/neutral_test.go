package tools

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestValidateNeutral(t *testing.T) {
	schema := json.RawMessage(`{"type":"object"}`)
	if err := ValidateNeutral("get_time", "", schema); err != nil {
		t.Errorf("custom tool refused: %v", err)
	}
	if err := ValidateNeutral("get_time", "custom", nil); err != nil {
		t.Errorf("custom tool without schema refused: %v", err)
	}
	if err := ValidateNeutral("web_search", "web_search_20250305", nil); err == nil || !strings.Contains(err.Message, "server tool") {
		t.Errorf("server tool not refused with the limitation message: %v", err)
	}
	for _, name := range []string{"", "bad name", strings.Repeat("a", 65), "semi;colon"} {
		if err := ValidateNeutral(name, "", schema); err == nil {
			t.Errorf("name %q accepted", name)
		}
	}
	for _, s := range []string{`[1]`, `"x"`, `3`} {
		if err := ValidateNeutral("t", "", json.RawMessage(s)); err == nil {
			t.Errorf("schema %s accepted", s)
		}
	}
	if err := ValidateNeutral("t", "", json.RawMessage(`null`)); err != nil {
		t.Errorf("null schema refused: %v", err)
	}
}
