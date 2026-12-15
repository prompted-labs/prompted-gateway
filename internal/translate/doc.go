// Package translate owns the upstream-neutral parse of an Anthropic Messages
// request into the canonical upstream.Request (ParseRequest), and the assembly of
// a neutral event stream into a non-streamed Anthropic response (Assemble). It
// never fabricates content: every assembled block reflects a real upstream event.
// Upstream-specific wire shapes live in the adapters, not here.
package translate
