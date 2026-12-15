package stream

// Wire structs of the neutral relay. The reasoning-block literals (the signature
// delta type and the redacted-thinking block type) live here and in the
// canonical parse only (a structural allowlist test enforces this).

type wireMessageStart struct {
	Type    string         `json:"type"`
	Message wireMessageObj `json:"message"`
}

type wireMessageObj struct {
	ID           string       `json:"id"`
	Type         string       `json:"type"`
	Role         string       `json:"role"`
	Model        string       `json:"model"`
	Content      []any        `json:"content"`
	StopReason   *string      `json:"stop_reason"`
	StopSequence *string      `json:"stop_sequence"`
	Usage        wireStartUse `json:"usage"`
}

type wireStartUse struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
}

type wireBlockStart struct {
	Type         string `json:"type"`
	Index        int    `json:"index"`
	ContentBlock any    `json:"content_block"`
}

type wireTextBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type wireThinkingBlock struct {
	Type     string `json:"type"`
	Thinking string `json:"thinking"`
}

type wireRedactedBlock struct {
	Type string `json:"type"`
	Data string `json:"data"`
}

type wireToolBlock struct {
	Type  string         `json:"type"`
	ID    string         `json:"id"`
	Name  string         `json:"name"`
	Input map[string]any `json:"input"`
}

type wireBlockDelta struct {
	Type  string `json:"type"`
	Index int    `json:"index"`
	Delta any    `json:"delta"`
}

type wireTextDelta struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type wireThinkingDelta struct {
	Type     string `json:"type"`
	Thinking string `json:"thinking"`
}

type wireSignatureDelta struct {
	Type      string `json:"type"`
	Signature string `json:"signature"`
}

type wireInputJSONDelta struct {
	Type        string `json:"type"`
	PartialJSON string `json:"partial_json"`
}

type wireBlockStop struct {
	Type  string `json:"type"`
	Index int    `json:"index"`
}

type wireMessageDelta struct {
	Type  string         `json:"type"`
	Delta wireDeltaBody  `json:"delta"`
	Usage wireDeltaUsage `json:"usage"`
}

type wireDeltaBody struct {
	StopReason   string  `json:"stop_reason"`
	StopSequence *string `json:"stop_sequence"`
}

type wireDeltaUsage struct {
	InputTokens          *int `json:"input_tokens,omitempty"`
	OutputTokens         int  `json:"output_tokens"`
	CacheReadInputTokens *int `json:"cache_read_input_tokens,omitempty"`
}

// newWireRedactedBlock and newWireSignatureDelta are the only constructors that
// spell the reasoning wire literals; relay.go calls them (the structural allowlist test covers this).
func newWireRedactedBlock(m ReasoningMaterial) wireRedactedBlock {
	return wireRedactedBlock{Type: "redacted_thinking", Data: m.Encoded()}
}

func newWireSignatureDelta(m ReasoningMaterial) wireSignatureDelta {
	return wireSignatureDelta{Type: "signature_delta", Signature: m.Encoded()}
}
