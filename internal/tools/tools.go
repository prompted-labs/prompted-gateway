// This package implements the tool-use validation stages as focused,
// independently-testable pieces rather than one monolithic translator:
//
//   - neutral.go      - ValidateNeutral: upstream-neutral tool validation (name
//     constraint, input_schema must be an object, server tools refused). It never
//     rewrites a tool into any upstream shape; adapters project the validated
//     definition.
//   - tool_choice.go  - ValidateToolChoiceThinking: illegal tool_choice and
//     thinking combinations become a typed invalid_request_error.
//   - tool_choice.go  - ForcedToolNudge + ComplianceMeter: an honest,
//     probabilistic forced-tool nudge and a meter that counts how often a
//     nudged request produced the forced tool call. Both are helpers; nothing
//     in the request path calls them yet.
//   - server_tools.go - ClassifyTool + ServerToolLimitation: server tools
//     surface a real typed limitation, never a silent or fake acceptance.
//
// Every client-correctable failure is returned as an *envelope.APIError so the
// shared error envelope renders it; this package never writes HTTP directly and
// never fabricates a capability the upstream cannot honestly deliver.

package tools
