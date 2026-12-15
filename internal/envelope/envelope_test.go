package envelope

import (
	"encoding/json"
	"testing"
)

// TestErrorObjectShape guards the JSON field names of the shared error object so
// the constructor emits a spec-valid Anthropic error body.
func TestErrorObjectShape(t *testing.T) {
	b, err := json.Marshal(ErrorObject{Type: "error", Error: Detail{Type: "invalid_request_error", Message: "x"}})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if _, ok := m["type"]; !ok {
		t.Error(`missing top-level "type" field`)
	}
	if _, ok := m["error"]; !ok {
		t.Error(`missing "error" field`)
	}
}
