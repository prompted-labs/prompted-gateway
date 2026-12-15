// Package thinking validates the request-side Anthropic `thinking` parameter in an
// upstream-neutral way: it parses and shape-checks the object and nothing more.
// How an upstream honours the client's request is the adapter's business.
//
// Hard invariant: this package NEVER emits a `thinking` or `redacted_thinking`
// content block and NEVER emits any signature, real or synthesized. Genuine
// upstream reasoning reaches the client only through the neutral event stream,
// and the structural gates police where a reasoning spelling may
// appear.
package thinking
