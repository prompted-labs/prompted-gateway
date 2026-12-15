// Package transport is the ChatGPT route's HTTP layer: the one place that talks
// to the pinned host. It owns what travels on the wire and nothing about what
// the body means.
//
//   - Host. The base URL is a compile-time constant. No environment variable,
//     configuration field or alias entry changes it, and the credential
//     authorizer (codexstore) independently refuses any other host.
//   - Identity. The user agent is "prompted-gateway/<version>". The header set
//     is built from scratch: Content-Type, Accept, User-Agent, plus the
//     credential headers the authorizer applies on every attempt. Nothing the
//     client sent is copied, and no header names any product other than this
//     gateway.
//   - Network posture. The proxy environment is ignored, redirects are never
//     followed (a 3xx comes back as a protocol error and no second request is
//     made), compression is off so no header outside the allowlist is added,
//     and keep-alive is off so closing a stream ends its connection.
//   - Credentials. Every request goes through codexstore.Store.Do: the
//     credential check runs before any request is built, a fresh request is
//     built and authorized per attempt, and a 401 gets the re-read rule (at
//     most one retry, and only with a different token). A caller never sees a
//     401.
//   - Liveness and bounds. Connect 10 s (real time); first event 120 s, idle
//     300 s on raw body bytes, total 30 min (on the injected stream.Clock); SSE
//     line 1 MiB, SSE event 4 MiB, whole stream 256 MiB.
//
// What it hands back is neutral. A successful call yields a Stream of SSE
// events (event name plus data bytes); decoding them, judging whether a stream
// that ended did so on a terminal event, sealing reasoning and mapping errors
// to the closed client table belong to later layers. A failure before the
// stream is a typed value from errors.go, a status error with only bounded
// structured fields, or a codexstore error passed through unchanged. No
// upstream text, URL or credential is ever part of an error.
//
// Test seam. Config.TestRoundTripper replaces the connection layer so
// handler-chain tests can point the pinned authorizer at a local stub; the
// request still carries the pinned URL and still passes the authorizer. Non-test
// code may set it only in the form the source gate (RunTransportSeamGate)
// accepts.
package transport
