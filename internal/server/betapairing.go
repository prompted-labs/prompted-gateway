package server

import "strings"

// The anthropic-beta header ↔ request-body-field atomic pairing rule —
// the single highest-value Claude-Code-specific correctness rule.
//
// Open list: anthropic-beta is an OPEN LIST. Beta tokens are forwarded VERBATIM and
// never allowlisted — a gateway pinned to a stale allowlist silently strips the
// next capability Claude Code gains.
//
// Atomic pairs: a capability that adds a request-body field always pairs it with a beta
// header, and the pair MUST travel together. Forwarding one half without the
// other yields a hard 400 upstream; only when BOTH halves are absent together
// does the feature degrade quietly. reconcile() is the safety net that guarantees
// the gateway never emits a half-pair for a known feature: for each known pair it
// keeps both halves or strips both — never one. Unknown beta tokens (the open
// list) are always forwarded verbatim.

// featurePairs maps a known anthropic-beta token to the request-body field it is
// paired with (the verbatim feature-pass-through table). It is intentionally an
// ATOMICITY map, not an allowlist: tokens absent from it are still forwarded
// verbatim (open list) — the map only names the pairs whose two halves must move
// together.
var featurePairs = map[string]string{
	"context-management-2025-06-27":          "context_management",
	"interleaved-thinking-2025-05-14":        "thinking",
	"fine-grained-tool-streaming-2025-05-14": "", // header-only toggle; no dedicated top-level body field
	"output-config-2025-06-27":               "output_config",
	"structured-outputs-2025-06-27":          "output_config",
	"token-counting-2024-11-01":              "",
}

// parseBetaHeader splits a comma-separated anthropic-beta header into trimmed,
// non-empty tokens, preserving order and dropping only blank entries. It never
// rewrites token values (open-list, verbatim).
func parseBetaHeader(header string) []string {
	if strings.TrimSpace(header) == "" {
		return nil
	}
	parts := strings.Split(header, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// reconcile enforces the atomic beta↔body-field pairing rule. It returns the beta
// tokens and body to forward upstream such that no KNOWN feature is ever a
// half-pair:
//
//   - both halves present  → both forwarded (feature active);
//   - only the beta present → beta stripped (feature degrades quietly, no 400);
//   - only the field present → field stripped (feature degrades quietly, no 400);
//   - neither present       → nothing to do;
//   - unknown beta token    → forwarded verbatim (open list).
//
// A feature whose paired body field is "" (header-only toggle) is always kept —
// there is no field half to desync from. body is mutated in place and also
// returned for convenience; stripped names the features that were desynced and
// collapsed to absent (for honest logging/observability).
func reconcile(betaTokens []string, body map[string]any) (outBeta []string, outBody map[string]any, stripped []string) {
	if body == nil {
		body = map[string]any{}
	}

	present := make(map[string]bool, len(betaTokens))
	for _, t := range betaTokens {
		present[t] = true
	}

	// Decide, per known pair, whether to drop the beta token.
	dropBeta := make(map[string]bool)
	for token, field := range featurePairs {
		if field == "" {
			continue // header-only toggle: no field half, always keep
		}
		hasBeta := present[token]
		_, hasField := body[field]
		switch {
		case hasBeta && hasField:
			// intact pair — keep both
		case hasBeta && !hasField:
			// beta without its field → strip the beta (degrade quietly)
			dropBeta[token] = true
			stripped = append(stripped, token)
		case !hasBeta && hasField:
			// field without its beta → strip the field (degrade quietly)
			delete(body, field)
			stripped = append(stripped, field)
		}
	}

	outBeta = make([]string, 0, len(betaTokens))
	for _, t := range betaTokens {
		if dropBeta[t] {
			continue
		}
		outBeta = append(outBeta, t)
	}
	return outBeta, body, stripped
}
