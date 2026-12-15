package translate

import "github.com/prompted-labs/prompted-gateway/internal/stream"

// The non-streamed response wire spellings of the reasoning blocks. This file
// and canonical.go are the translate package's only holders of those literals
// (a structural allowlist test enforces this).

func setSignature(block map[string]any, m stream.ReasoningMaterial) {
	block["signature"] = m.Encoded()
}

func redactedBlock(m stream.ReasoningMaterial) map[string]any {
	return map[string]any{"type": "redacted_thinking", "data": m.Encoded()}
}
