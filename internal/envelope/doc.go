// Package envelope owns the single shared response-envelope and error-envelope
// constructors that every response and error path funnels through. Centralizing
// construction here is the structural fix that keeps all errors — including 422
// validation errors — inside a spec-valid Anthropic error object, fixing it
// at the root rather than per route.
// It synthesizes id / service_tier honestly and preserves underlying error
// wording, never re-wrapping.
package envelope
