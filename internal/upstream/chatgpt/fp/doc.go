// Package fp is the fixture projector. It turns a raw ChatGPT route capture, a
// Server-Sent Events byte stream, into a fixture that is safe to keep: every
// string that is not in a closed set of protocol words is replaced by a
// synthetic value of the same byte length and the same character classes, so the
// fixture decodes to the same event sequence and carries nothing the upstream
// said.
//
// What is kept: event names and "type" values in the known Responses catalogue,
// field names in the known field set (plus the tool-argument names the caller
// passes in Config), numbers, booleans and null, and strings in the closed value
// sets (status, role, item type, incomplete reason, stop and finish enums).
// Everything else is replaced: any other string value, any unknown field name,
// any unknown event name. An encrypted payload takes the synthetic marker form
// (row C-13 of the credential coverage matrix in internal/gates, which lists the
// credential shapes the repository must never leak or commit). Tool "arguments"
// strings are parsed and projected recursively, and the fragments of an argument
// stream keep their byte boundaries.
//
// Keying. The synthetic value is a function of the string's first-seen index in
// the run, its byte length and its character-class mask, and of nothing else:
// not a hash of the input, not a keyed hash. Equal inputs map to equal outputs
// inside one run (a tool call id still correlates), the mapping is injective
// inside the run, and a run whose alphabet for some length and mask is exhausted
// fails closed with ErrExhausted instead of reusing a value. Two runs over
// inputs that differ only by a bijection of same-shape strings are
// byte-identical.
//
// Report. A projection also yields a names-only report: which unknown fields and
// events were replaced and which comment or non-data lines were dropped. It
// never holds a value, not even a length of one. It is written next to the
// fixture in the caller's directory and is never committed.
//
// Files. Raw captures live in process memory. If a scratch directory is wanted,
// NewScratch makes one that is mode 0700, owned by the current user and outside
// any repository tree, and Close removes it. Write refuses a directory that is
// open to group or other, owned by someone else, or inside a repository, and it
// never overwrites a file.
//
// The package holds no network client and reads no environment variable.
package fp
