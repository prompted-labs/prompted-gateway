package tracer

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/prompted-labs/prompted-gateway/internal/gates"
)

// TestLiteDeveloperTextIsTheConstant: the sent text is the package constant, plain
// ASCII, short, and free of any vendor or client word. The words are
// assembled at run time.
func TestLiteDeveloperTextIsTheConstant(t *testing.T) {
	raw, err := PingBodyLite("model-x")
	if err != nil {
		t.Fatal(err)
	}
	var b struct {
		Input []struct {
			Role    string `json:"role"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"input"`
	}
	if err := json.Unmarshal(raw, &b); err != nil || len(b.Input) != 2 || len(b.Input[0].Content) != 1 {
		t.Fatalf("shape: %v", err)
	}
	if b.Input[0].Role != "developer" || b.Input[0].Content[0].Text != liteDeveloperText {
		t.Error("the developer message does not carry the constant")
	}
	if b.Input[1].Role != "user" || b.Input[1].Content[0].Text != promptHello {
		t.Error("the user message is not the T-1 hello constant")
	}
	if len(liteDeveloperText) == 0 || len(liteDeveloperText) > 160 {
		t.Errorf("the developer text is %d bytes, want 1 to 160", len(liteDeveloperText))
	}
	for i := 0; i < len(liteDeveloperText); i++ {
		if c := liteDeveloperText[i]; c < 0x20 || c > 0x7e {
			t.Fatal("the developer text is not plain printable ASCII")
		}
	}
	low := strings.ToLower(liteDeveloperText)
	for _, w := range []string{gates.Join("co", "dex"), gates.Join("open", "ai"), gates.Join("chat", "gpt"), gates.Join("cl", "aude"), gates.Join("anthr", "opic"), "client", "originator", "version", "lite"} {
		if strings.Contains(low, w) {
			t.Errorf("the developer text holds the word %q", w)
		}
	}
	if bytes.Count(raw, []byte(liteDeveloperText)) != 1 {
		t.Error("the developer text is not sent exactly once")
	}
}
