// Package auth owns the client-facing authentication gate on every route. It
// verifies inbound Claude Code requests under Mode 1 (x-api-key / Authorization
// Bearer, constant-time compared against an operator secret) and Mode 2
// (bearer-token passthrough with a structural shape check). The client
// credential authenticates the client to the gateway and dies at the boundary:
// it is never forwarded to any upstream, logged, or persisted. This gate is
// decoupled from every upstream credential.
//
// The gate (Gate), its HTTP middleware (Gate.Middleware), and the failed-attempt
// rate-limit control live here. Mode 2 is a structural shape check, not
// authentication ("unauthenticated with a shape check"); Mode 1 is a real
// constant-time secret comparison.
package auth
