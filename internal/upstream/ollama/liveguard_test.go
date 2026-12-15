package ollama

import (
	"encoding/json"
	"fmt"
	"testing"
)

// liveGuard is the guard every live check runs before any inference
// call: the daemon's own /api/tags listing must show each wanted model, locally
// served (no remote_host, no remote_model) and with no :cloud or -cloud suffix.
// It lives outside the live build tag so its own test runs everywhere.
func liveGuard(tagsJSON []byte, want ...string) error {
	var w tagsWire
	if err := json.Unmarshal(tagsJSON, &w); err != nil {
		return fmt.Errorf("unreadable /api/tags: %w", err)
	}
	usable := map[string]bool{}
	for _, m := range w.Models {
		usable[NormalizeName(m.Name)] = m.RemoteHost == "" && m.RemoteModel == "" && !hasCloudSuffix(m.Name)
	}
	for _, m := range want {
		if hasCloudSuffix(m) {
			return fmt.Errorf("model %q has a cloud suffix", m)
		}
		ok, listed := usable[NormalizeName(m)]
		if !listed {
			return fmt.Errorf("model %q is not listed by the daemon", m)
		}
		if !ok {
			return fmt.Errorf("model %q is listed as a remote or cloud model", m)
		}
	}
	return nil
}

// TestLiveGuardRefusesNonLocalModels: the guard fails on each way a model
// can be non-local or absent, and passes a plain local listing. (A live test that
// wants a model calls it before its first inference request.)
func TestLiveGuardRefusesNonLocalModels(t *testing.T) {
	tags := []byte(`{"models":[
		{"name":"qwen3:4b","capabilities":["completion"]},
		{"name":"rem:latest","capabilities":["completion"],"remote_host":"https://x.invalid"},
		{"name":"rem2:latest","capabilities":["completion"],"remote_model":"y"},
		{"name":"glm-flash:cloud","capabilities":["completion"]},
		{"name":"deep-cloud","capabilities":["completion"]}]}`)
	if err := liveGuard(tags, "qwen3:4b"); err != nil {
		t.Fatalf("a local model was refused: %v", err)
	}
	for _, m := range []string{"rem", "rem2:latest", "glm-flash:cloud", "deep-cloud", "absent:latest"} {
		if err := liveGuard(tags, m); err == nil {
			t.Errorf("%q passed the guard", m)
		}
	}
	if err := liveGuard([]byte("not json"), "qwen3:4b"); err == nil {
		t.Error("an unreadable listing passed the guard")
	}
}
