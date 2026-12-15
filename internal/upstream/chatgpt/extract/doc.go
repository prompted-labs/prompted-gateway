// Package extract is the independent extractor: it reads a raw
// Responses event stream, as a ChatGPT capture holds it, and returns the neutral
// event sequence the gateway's decoder is expected to produce, with every string
// reduced to its byte length. It is written from the Responses stream
// format and shares no code with the decoder, so that agreement between the two
// is evidence rather than an echo.
//
// Uses.
//   - Parity. A capture and its projection must give the same
//     sequence: Parity(Extract(raw), Extract(projected)) is empty. Lengths are
//     what a projection preserves, so a changed length, a reordered or dropped
//     event, or a changed count is a difference.
//   - A check on the decoder. Its output, with strings reduced to lengths, must
//     equal Extract's over the same fixture.
//
// The mapping, the extractor's contract:
//   - A function_call item opens a tool_use block when it is added (name and call
//     id lengths); its argument fragments are ToolInputDelta; its done event stops
//     the block.
//   - A message item opens a text block at its first output text delta and stops it
//     at the item's done event.
//   - A reasoning item opens nothing until its first summary text delta, which
//     opens a thinking block. A new summary part stops the previous part's block
//     (one thinking block per part). At the item's done event a still-open
//     thinking block gets ReasoningMaterial (when the item carries an encrypted
//     payload) and stops; with no thinking block open and a payload present, a
//     redacted_thinking block is opened and stopped, carrying the payload's length.
//   - At most one block is open at a time: events of another item wait until
//     the open block stops, then are replayed in arrival order.
//   - response.completed ends with Usage then Stop (tool_use when any function_call
//     item was seen, else end_turn). response.incomplete maps max_output_tokens to
//     max_tokens and content_filter to refusal; any other reason is an Error.
//     response.failed and error are Errors. All four are terminal.
//   - Every other event is Ignored (its name length is kept). The prelude events
//     are among them.
//
// Usage counts follow the upstream's counting: the input count is the upstream's
// input minus its cached part (not below zero).
//
// The package reads bytes and nothing else: no files, no network, no environment.
package extract
