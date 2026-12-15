// Package stream owns the stream-first response pipeline: the upstream-neutral
// event currency, the relay that projects it onto the Anthropic Messages SSE
// sequence (commit point, pings, caps, a single termination path: a real
// `event: error` then a deterministic close, never a silent replay), and the
// shared error-envelope seam.
package stream
