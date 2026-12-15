package tokens

import (
	"encoding/json"
	"testing"
)

func TestEstimateEmptyBody(t *testing.T) {
	n, err := NewEstimator().Estimate("claude-sonnet-4.5", nil)
	if err != nil {
		t.Fatalf("Estimate(nil) error: %v", err)
	}
	if n != 0 {
		t.Errorf("Estimate(nil) = %d, want 0", n)
	}
}

func TestEstimateStringContentScalesWithText(t *testing.T) {
	small := json.RawMessage(`{"model":"claude-sonnet-4.5","messages":[{"role":"user","content":"hi"}]}`)
	large := json.RawMessage(`{"model":"claude-sonnet-4.5","messages":[{"role":"user","content":"` +
		repeat("word ", 200) + `"}]}`)

	est := NewEstimator()
	nSmall, _ := est.Estimate("claude-sonnet-4.5", small)
	nLarge, _ := est.Estimate("claude-sonnet-4.5", large)

	if nLarge <= nSmall {
		t.Errorf("larger input should estimate more tokens: small=%d large=%d", nSmall, nLarge)
	}
	if nSmall <= 0 {
		t.Errorf("non-empty input should estimate > 0 tokens, got %d", nSmall)
	}
}

func TestEstimateBlockArrayContent(t *testing.T) {
	body := json.RawMessage(`{"model":"claude-haiku-4.5","messages":[{"role":"user","content":[{"type":"text","text":"hello world this is a block"}]}]}`)
	n, err := NewEstimator().Estimate("claude-haiku-4.5", body)
	if err != nil {
		t.Fatalf("Estimate error: %v", err)
	}
	if n <= 0 {
		t.Errorf("block-array content should estimate > 0 tokens, got %d", n)
	}
}

// TestEstimateModelAwareTokenizer asserts the estimate is model-aware: the newer
// tokenizer generation produces a larger count for the same text (~30% more).
func TestEstimateModelAwareTokenizer(t *testing.T) {
	body := json.RawMessage(`{"messages":[{"role":"user","content":"` + repeat("token ", 100) + `"}]}`)
	est := NewEstimator()
	nOld, _ := est.Estimate("claude-sonnet-4.5", body)
	nNew, _ := est.Estimate("claude-sonnet-5-20260101", body)
	if nNew <= nOld {
		t.Errorf("newer tokenizer generation should estimate more tokens: old=%d new=%d", nOld, nNew)
	}
}

func TestEstimateSystemAndTools(t *testing.T) {
	body := json.RawMessage(`{"system":"You are a helpful assistant with a long system prompt.","messages":[{"role":"user","content":"hi"}],"tools":[{"name":"calc","description":"does math"}]}`)
	n, err := NewEstimator().Estimate("claude-sonnet-4.5", body)
	if err != nil {
		t.Fatalf("Estimate error: %v", err)
	}
	// system + tools text should push the estimate above a bare "hi".
	bare, _ := NewEstimator().Estimate("claude-sonnet-4.5", json.RawMessage(`{"messages":[{"role":"user","content":"hi"}]}`))
	if n <= bare {
		t.Errorf("system+tools should raise the estimate: with=%d bare=%d", n, bare)
	}
}

func repeat(s string, n int) string {
	out := make([]byte, 0, len(s)*n)
	for i := 0; i < n; i++ {
		out = append(out, s...)
	}
	return string(out)
}
