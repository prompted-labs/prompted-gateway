// Package tracer is the ChatGPT tracer's code. It holds the ten cases T-1 to T-10
// and the orphan variant (T-11a and T-11b), the request bodies they send, and a
// runner that sends them and records what came back. It runs nothing by itself:
// a live run is started separately and explicitly, and every test here is offline.
// The case ids T-n are defined in cases.go.
//
// Production transport and authorizer. The runner talks to a *transport.Transport,
// the same type and constructor the gateway's ChatGPT route uses, and NewTransport
// builds it from a codexstore.Store, whose authorizer stamps the credential and
// pins the host inside Store.Do. The only thing hand-built is the request body.
// This package sets no header, builds no request, holds no HTTP client and reads
// no environment variable; a source test keeps that true.
//
// The offline check. NewTransport reads one package-level seam variable
// (transportSeam, nil in production) and passes it as the transport's test round
// tripper, the one form the source gate accepts. Tests assign it from
// export_test.go with a recording round tripper, which makes the host and
// header allowlist a check of this package's own transport instance, through the
// recording seam, before any live call.
//
// What a run records: per request, whether it was accepted, the structured error
// fields when it was not (status, code, type and param only, never message text),
// the event names, the neutral event sequence from the independent extractor,
// usage counts, the effective reasoning context word, the sizes of encrypted
// payloads, the output item types, and for the loose-schema case the JSON type of
// each argument. Response header names are recorded when the stream can report
// them. A raw capture is held in memory only, for the fixture projector; this
// package never writes it anywhere.
//
// Stop rules. A 403, or a rejection whose structured fields point at identity,
// ends the run with a *StopError. The tracer never works around such a refusal
// by borrowing Codex's instruction text, a client-named header or an originator
// field: if the service demands one, the run stops and the caller decides what
// to do.
package tracer
