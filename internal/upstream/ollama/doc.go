// Package ollama is the Ollama adapter: the one owner of
// translation, transport and decode for the local Ollama daemon's
// Anthropic-compatible POST /v1/messages surface. It implements
// upstream.Upstream.
//
// Shape of the adapter:
//
//   - project.go: BuildBody, the filtering projection. The body is the
//     canonical request with fields REMOVED or REPLACED, never synthesized. The
//     single gateway-chosen value is "stream": true (every route has one decode
//     path).
//   - transport.go: the HTTP client (no proxy, no redirects, no credential, a
//     static header allowlist) and the three timers driven by a
//     stream.Clock.
//   - decoder.go: Anthropic SSE from the daemon to neutral stream.Events, with
//     bounded line, event and stream sizes and the terminal rule (a stream
//     that ends without its terminal event is an error, never a clean EOF).
//   - adapter.go: Open (read-ahead to the commit point) and the Adapter
//     type.
//   - capabilities.go: the Ollama column of the capability table, with the
//     per-model overlay filled from the cache.
//   - overlay.go: the cache of GET /api/tags and GET /api/ps: 2 s
//     timeout, one attempt, tags re-read at most once per 60 s and only for a
//     model the cache does not list, ps at most once per 30 s, a failure keeps the
//     previous cache.
//   - preflight.go: the checks that run before any inference call (not chat, no
//     tools, no vision, overflow against the loaded context), the per-request
//     thinking decision, and the post-hoc truncation detector.
//   - egress.go: the egress classification.
//
// Every client-visible error is built from the closed message table in package
// upstream; this package owns no message text, and upstream text, Go error
// strings and request values never enter an error. Thinking that the client did
// not ask for is hidden: a request that did not enable thinking, or
// whose model cannot think, gets no thinking events at all; a request that did
// gets the upstream's raw reasoning text, unsigned.
package ollama
