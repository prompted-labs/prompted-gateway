# Fixture provenance

These six files are minimized stand-ins for six streamed replies from the
ChatGPT route, captured once with the live tracer on one account. They are not
captures. Every string in them is a field name, an event name, a closed-set
protocol word, or a `synth-` placeholder; every id is a counter-numbered
placeholder; the one opaque field is a fixed placeholder; timestamps are one
constant; the one event name the decoder does not register is replaced by the
stand-in name `response.metadata` with an empty object. The structure (event
order, field names, nesting, fragment boundaries) is the capture's. No value
from a capture is in this directory.

They were produced by `internal/upstream/chatgpt/fixmin` (`cmd/minimize` prints
only hashes). The committed files are a fixed point of `fixmin.Minimize`, and
`TestCommittedFixtures` runs `fixmin.Scan` over every file in this directory, so a
real-looking value (a long opaque string, a number that looks like a time, free
text, an unknown key) fails the build. The only files allowed here are `.sse`
fixtures and this note.

The tracer's per-fixture projection reports are not committed.

| fixture | what the reply shows |
|---|---|
| message_turn.sse | a plain message turn |
| tool_call_turn.sse | the first reply of a tool round trip: a tool call |
| tool_round_trip_reply.sse | the second reply of the tool round trip |
| tool_call_required.sse | a forced tool call |
| reasoning_message_turn.sse | a message turn with a reasoning item |
| tool_call_strict_false.sse | a tool call with `strict` set to false |
