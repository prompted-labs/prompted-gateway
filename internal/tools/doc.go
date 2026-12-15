// Package tools owns the upstream-neutral tool-use validation: tool-name and
// input_schema checks, tool_choice and thinking validation, the honest-limitation
// surface for server-side tools, and a best-effort forced-tool_choice nudge
// (honestly probabilistic) with a meter for measuring how often a nudged request
// produces the forced tool call. The nudge and the meter are helpers: the
// request path does not call them yet, so the gateway today does not rewrite a
// prompt to force a tool.
package tools
