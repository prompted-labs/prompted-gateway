// Package models owns the alias table and the /v1/models surface: it loads and
// validates the operator's alias file, resolves the model name a client sends to
// an upstream and an upstream model (a disclosed alias, or the native
// <kind>/<model> form), and reshapes the table into the Anthropic models schema.
// A name that resolves to nothing fails closed with a typed error; no request is
// ever silently routed to a model the operator did not name, and the capabilities
// disclosed for a route are the upstream's own, never an overclaim.
package models
