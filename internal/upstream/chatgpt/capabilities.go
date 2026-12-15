package chatgpt

import "github.com/prompted-labs/prompted-gateway/internal/upstream"

// Capabilities implements upstream.Upstream. It is the ChatGPT column of the
// capability table for every upstream.Items() entry, as the translator, the
// decoder and the live tracer settled it. It never performs I/O and ignores the
// model: no per-model overlay exists for this upstream.
//
// Two rows turn on a fact the live tracer did not observe, and each says so:
// replay of a sealed reasoning item (the service was never shown one back, so the
// gateway drops a history's thinking blocks and says so), and the `instructions`
// field when a request has no system prompt.
func (a *Adapter) Capabilities(string) upstream.CapabilitySet {
	g, d, t := upstream.StatusGenuine, upstream.StatusDegrade, upstream.StatusTypedError
	row := func(s upstream.Status, note string) upstream.Disposition {
		return upstream.Disposition{Status: s, Note: note}
	}
	return upstream.CapabilitySet{
		Kind: upstream.KindChatGPT,
		Items: map[upstream.Item]upstream.Disposition{
			upstream.ItemCountTokens:         row(d, "estimated by the gateway; header x-prompted-gateway-token-count: estimate"),
			upstream.ItemForcedToolChoice:    row(g, "any and a named tool are forwarded as required and a named function; a required choice together with the default effort produced a tool call with no reasoning in the live trace"),
			upstream.ItemCacheControl:        row(d, "markers are not forwarded; counts are the upstream's own cached-token counts"),
			upstream.ItemCitations:           row(t, "refused before any call"),
			upstream.ItemPDFDocument:         row(t, "refused before any call; send the text as a text block"),
			upstream.ItemTextDocument:        row(d, "inlined as a text block with the same text"),
			upstream.ItemURLImages:           row(t, "refused before any call; send base64"),
			upstream.ItemBase64Images:        row(g, "passed as an image part"),
			upstream.ItemStreamedErrorEvents: row(g, "a failure event in the stream is mapped to the closed error table; one in front of any output is an error response"),
			upstream.ItemThinkingSignature:   row(d, "a reasoning item that comes back is sealed into the signature (the sealed value is opaque and bound to the model); replaying it was not observed live, so a history's thinking blocks are dropped on the next request and the response says nothing more than this note"),
			upstream.ItemThinkingWhenOff:     row(g, "no reasoning is requested; reasoning items the service returns anyway are dropped, never shown"),
			upstream.ItemBudgetTokens:        row(d, "mapped to an effort band; the token budget itself is not enforced"),
			upstream.ItemToolJSONStreaming:   row(g, "argument fragments are relayed as they arrive"),
			upstream.ItemToolIDs:             row(d, "the tool_use id is the upstream call_ id, passed verbatim; the upstream's own item id is not carried"),
			upstream.ItemToolResultIsError:   row(d, "the flag is dropped; the result text is sent"),
			upstream.ItemSampling:            row(d, "omitted: the upstream route takes none of temperature, top_p or top_k"),
			upstream.ItemMaxTokens:           row(d, "not sent; the gateway enforces it only on non-streamed responses"),
			upstream.ItemStopSequences:       row(d, "not sent; the gateway enforces them only on non-streamed responses, and Claude Code streams, so streamed requests are not enforced"),
			upstream.ItemAssistantPrefill:    row(d, "an assistant turn last in the history is sent as a normal assistant message; whether the model continues it is not verified"),
			upstream.ItemServerTools:         row(t, "refused before any call"),
			upstream.ItemMetadataUserCM:      row(d, "dropped; never forwarded"),
			upstream.ItemMessageBatches:      row(g, "in memory; lost on restart"),
			upstream.ItemUpstreamUnavailable: row(t, "fixed messages from the closed table"),
			upstream.ItemContextOverflow:     row(t, "the upstream's context-length error is a typed prompt_too_long"),
			upstream.ItemNonChatModel:        row(g, "not applicable: the route has no such preflight"),
			upstream.ItemCredentialExpired:   row(t, "an expired ChatGPT login is answered with a fixed message naming the remedy; no request is sent"),
			upstream.ItemPlanLimit:           row(t, "a rate-limit error, with retry-after when the upstream gave an integer"),
		},
		Enforce: upstream.Enforcement{StopSequences: true, MaxTokens: true},
	}
}
