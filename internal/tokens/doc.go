// Package tokens owns the count_tokens endpoint's model-aware tokenizer estimate
// (documented and honestly disclosed as an estimate). Claude Code's own
// auto-compaction logic depends on this count firing at a realistic point.
//
// No upstream this gateway serves returns an authoritative count for this
// endpoint, so the value is a genuine gateway-side estimate — disclosed honestly (the count_tokens
// handler sets an x-prompted-gateway-token-count: estimate header) and never
// claimed as an upstream number.
package tokens
