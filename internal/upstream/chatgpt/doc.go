// Package chatgpt is the ChatGPT upstream: the one place that composes the
// login store reader (internal/upstream/chatgpt/internal/codexstore), the
// pinned transport (transport), the request translator (translate), the reply
// decoder (decode), the reasoning seal (seal) and the error table (apierr)
// behind the upstream.Upstream seam.
//
// What this package builds:
//
//   - Adapter, the upstream.Upstream for KindChatGPT. Only this package and its
//     subpackages may import the login store reader (the compiler enforces it:
//     the store lives under an internal directory of this tree).
//   - The startup surface the command package maps to exit codes: ValidateEnv
//     (a malformed store-location variable) and New (the store fails a check).
//   - Open, in a fixed order: the credential check (an expired store is the
//     expired-store error and nothing is sent), the translator (its refusals are
//     typed and also send nothing), the transport, then the decoder over the reply,
//     read ahead to the first substantive event so a failure ahead of any output
//     is an error of Open.
//   - Attempt accounting: every failure before an inference request was handed to
//     a round trip is marked not sent (upstream.MarkNotSent); each round trip the
//     HTTP client starts is noted (upstream.NoteAttempt), so the store's 401
//     re-read counts as a second attempt.
//   - The ChatGPT column of the capability table (capabilities.go).
//
// Reasoning replay is built and tested but off in every production
// adapter: the live tracer did not observe the service accepting a replayed
// reasoning item, so a history's thinking blocks are dropped and the capability
// table says so. Only a test file turns it on.
//
// Every client-visible message is a row of the closed table in internal/upstream.
// No upstream text, store value or path is ever copied into one.
//
// Not shipped: these subpackages are tooling for the live tracer and the
// evidence harness. None is linked into cmd/gateway (go list -deps ./cmd/gateway
// lists none of them): tracer, harness, fp, fixmin, extract, livetracer. The
// shipped subpackages are apierr, seal, decode, translate, transport and the
// internal codexstore.
package chatgpt
