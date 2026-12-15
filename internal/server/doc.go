// Package server owns HTTP routing, middleware, and route registration for the
// gateway. It maps the Anthropic Messages API surface — POST /v1/messages,
// POST /v1/messages/count_tokens, GET /v1/models — plus an operational health
// endpoint onto handlers, and is the seam where the auth gate, request
// translation, and shared response/error envelope are wired in.
//
// The surface is real: the shared header-construction middleware (request-id,
// anthropic-ratelimit-* and general response headers), the anthropic-version
// validation, the atomic anthropic-beta ↔ body-field pairing, and the mounting of
// the auth gate and error envelope on all three Anthropic routes live here.
package server
