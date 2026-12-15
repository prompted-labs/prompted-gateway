package ollama

import "github.com/prompted-labs/prompted-gateway/internal/upstream"

// Capabilities implements upstream.Upstream. It is the Ollama column of the
// capability table for every upstream.Items() entry, with the per-model overlay
// as the adapter has cached it: Overlay.Known is false until /api/tags has
// listed the model. It never performs I/O.
//
// The gateway enforces stop sequences on non-streamed responses and leaves
// max_tokens to the daemon.
func (a *Adapter) Capabilities(model string) upstream.CapabilitySet {
	g, d, t := upstream.StatusGenuine, upstream.StatusDegrade, upstream.StatusTypedError
	row := func(s upstream.Status, note string) upstream.Disposition {
		return upstream.Disposition{Status: s, Note: note}
	}
	return upstream.CapabilitySet{
		Kind:    upstream.KindOllama,
		Overlay: a.ov.overlayFor(NormalizeName(model), a.cfg.Clock.Now()),
		Items: map[upstream.Item]upstream.Disposition{
			upstream.ItemCountTokens:         row(d, "estimated by the gateway; header x-prompted-gateway-token-count: estimate"),
			upstream.ItemForcedToolChoice:    row(d, "forwarded; forcing may be ignored on Ollama"),
			upstream.ItemCacheControl:        row(d, "markers stripped; counts are the upstream's own cache counts"),
			upstream.ItemCitations:           row(t, "refused before any call"),
			upstream.ItemPDFDocument:         row(t, "refused before any call; send the text as a text block"),
			upstream.ItemTextDocument:        row(d, "inlined as a text block with the same text"),
			upstream.ItemURLImages:           row(t, "refused before any call; send base64"),
			upstream.ItemBase64Images:        row(g, "passed to vision models; when the model is listed without vision the request is refused before any call"),
			upstream.ItemStreamedErrorEvents: row(d, "the gateway emits an error event on truncation or size caps"),
			upstream.ItemThinkingSignature:   row(d, "thinking is unsealed; no tamper-proof value is produced"),
			upstream.ItemThinkingWhenOff:     row(d, "thinking blocks are hidden; models that think by default still spend tokens thinking"),
			upstream.ItemBudgetTokens:        row(d, "not enforced by Ollama"),
			upstream.ItemToolJSONStreaming:   row(d, "tool arguments may arrive as one delta"),
			upstream.ItemToolIDs:             row(d, "ids are the daemon's call_ ids, passed verbatim"),
			upstream.ItemToolResultIsError:   row(g, "passed"),
			upstream.ItemSampling:            row(g, "passed"),
			upstream.ItemMaxTokens:           row(g, "passed"),
			upstream.ItemStopSequences:       row(d, "model-dependent: not honoured by gemma4:e2b; on qwen3:4b it stops inside the thinking text and the answer comes back empty; the gateway enforces them only on non-streamed responses, and Claude Code streams, so streamed requests are not enforced"),
			upstream.ItemAssistantPrefill:    row(d, "passed; model-dependent: honoured by qwen3:4b, ignored by gemma4:e2b"),
			upstream.ItemServerTools:         row(t, "refused before any call"),
			upstream.ItemMetadataUserCM:      row(d, "passed; honouring is unverified"),
			upstream.ItemMessageBatches:      row(g, "in memory; lost on restart"),
			upstream.ItemUpstreamUnavailable: row(t, "fixed messages from the closed table"),
			upstream.ItemContextOverflow:     row(d, "typed prompt_too_long before inference when the model is loaded and the estimate exceeds its context; otherwise a log warning only"),
			upstream.ItemNonChatModel:        row(t, "refused before any call when the model is listed without completion, or without tools for a request with tools"),
			upstream.ItemCredentialExpired:   row(g, "not applicable: Ollama needs no credential"),
			upstream.ItemPlanLimit:           row(g, "not applicable: Ollama has no plan limit"),
		},
		Enforce: upstream.Enforcement{StopSequences: true, MaxTokens: false},
	}
}
