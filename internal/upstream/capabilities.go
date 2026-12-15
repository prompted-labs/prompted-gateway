package upstream

// Status is the disposition of one capability on one upstream.
type Status uint8

const (
	// StatusUnset means the adapter has not stated this item; the per-row test
	// fails on it.
	StatusUnset Status = iota
	// StatusGenuine: the upstream does the real thing.
	StatusGenuine
	// StatusDegrade: served with a disclosed difference.
	StatusDegrade
	// StatusTypedError: refused with a typed error from the closed table.
	StatusTypedError
	// StatusUnknown: the default is stated in Note and a tracer or per-row test
	// settles it; the table changes in the same commit that settles it.
	StatusUnknown
)

// String returns the wire spelling used in /v1/models and the docs table.
func (s Status) String() string {
	switch s {
	case StatusGenuine:
		return "genuine"
	case StatusDegrade:
		return "degrade"
	case StatusTypedError:
		return "typed_error"
	case StatusUnknown:
		return "unknown"
	}
	return ""
}

// Item names one row of the capability table. The adapter returns a Disposition for every Item in
// Items; the README short table, the repo doc full table and /v1/models
// capabilities are generated from the same values.
type Item string

// The capability table items, in table order.
const (
	ItemCountTokens         Item = "count_tokens"
	ItemForcedToolChoice    Item = "forced_tool_choice"
	ItemCacheControl        Item = "cache_control"
	ItemCitations           Item = "citations"
	ItemPDFDocument         Item = "pdf_document"
	ItemTextDocument        Item = "text_document"
	ItemURLImages           Item = "url_images"
	ItemBase64Images        Item = "base64_images"
	ItemStreamedErrorEvents Item = "streamed_error_events"
	ItemThinkingSignature   Item = "thinking_signature"
	ItemThinkingWhenOff     Item = "thinking_when_off"
	ItemBudgetTokens        Item = "budget_tokens"
	ItemToolJSONStreaming   Item = "tool_json_streaming"
	ItemToolIDs             Item = "tool_ids"
	ItemToolResultIsError   Item = "tool_result_is_error"
	ItemSampling            Item = "sampling"
	ItemMaxTokens           Item = "max_tokens"
	ItemStopSequences       Item = "stop_sequences"
	ItemAssistantPrefill    Item = "assistant_prefill"
	ItemServerTools         Item = "server_tools"
	ItemMetadataUserCM      Item = "metadata_user_context_management"
	ItemMessageBatches      Item = "message_batches"
	ItemUpstreamUnavailable Item = "upstream_unavailable"
	ItemContextOverflow     Item = "context_overflow"
	ItemNonChatModel        Item = "non_chat_or_no_tools_model"
	ItemCredentialExpired   Item = "credential_expired"
	ItemPlanLimit           Item = "plan_limit"
)

// Items lists every capability item in table order.
func Items() []Item {
	return []Item{
		ItemCountTokens, ItemForcedToolChoice, ItemCacheControl, ItemCitations,
		ItemPDFDocument, ItemTextDocument, ItemURLImages, ItemBase64Images,
		ItemStreamedErrorEvents, ItemThinkingSignature, ItemThinkingWhenOff,
		ItemBudgetTokens, ItemToolJSONStreaming, ItemToolIDs, ItemToolResultIsError,
		ItemSampling, ItemMaxTokens, ItemStopSequences, ItemAssistantPrefill,
		ItemServerTools, ItemMetadataUserCM, ItemMessageBatches,
		ItemUpstreamUnavailable, ItemContextOverflow, ItemNonChatModel,
		ItemCredentialExpired, ItemPlanLimit,
	}
}

// Disposition is one row's status and its disclosure gist.
type Disposition struct {
	Status Status
	// Note is the short disclosure text ("" when none).
	Note string
}

// Overlay is the per-model fact set an adapter has cached. Known is
// false when no fact is cached; every other field is then meaningless.
type Overlay struct {
	Known         bool
	Completion    bool
	Tools         bool
	Thinking      bool
	Vision        bool
	ContextLength int // loaded num_ctx, 0 when the model is not loaded
}

// Enforcement says which limits the GATEWAY enforces on non-streamed responses
// because the upstream does not (translate.Assemble reads it).
type Enforcement struct {
	StopSequences bool
	MaxTokens     bool
}

// CapabilitySet is the single source for /v1/models, the README table and the
// per-row tests.
type CapabilitySet struct {
	Kind    Kind
	Items   map[Item]Disposition
	Overlay Overlay
	Enforce Enforcement
}

// Get returns the disposition of it, or the zero Disposition (StatusUnset).
func (c CapabilitySet) Get(it Item) Disposition { return c.Items[it] }

// Missing returns the capability items the set has not stated, for the completeness
// test.
func (c CapabilitySet) Missing() []Item {
	var out []Item
	for _, it := range Items() {
		if c.Items[it].Status == StatusUnset {
			out = append(out, it)
		}
	}
	return out
}
