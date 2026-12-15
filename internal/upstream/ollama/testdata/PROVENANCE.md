# Fixture provenance

These four files are projected captures of the local Ollama daemon's
`POST /v1/messages` streaming reply (Ollama 0.40.20, model `qwen3:4b`, a local
model), taken with small synthetic prompts. They are
committed in projected form only; the raw captures were kept outside the
repository and discarded.

| File | Request shape | What it shows |
|---|---|---|
| `thinking_on.sse` | thinking enabled, one short question | a thinking block, then a text block, `end_turn` |
| `thinking_unsolicited.sse` | no thinking config, same question | the daemon thinks anyway (the gateway hides it) |
| `thinking_tool.sse` | thinking enabled, one synthetic `add` tool | a thinking block, then a `tool_use` block with one `input_json_delta`, `tool_use` stop |
| `max_tokens.sse` | thinking enabled, `max_tokens` 20 | a thinking block cut by the limit, `max_tokens` stop |

## Projection rules

- Structure, event order, event names, enums, stop reasons and every number
  (usage counts, indexes) are kept as captured.
- The message id is replaced by `msg_` plus synthetic characters of the same length;
  the tool id keeps its `call_` prefix with synthetic characters of the same length.
- Every thinking and text delta is replaced by synthetic text of the same byte length
  built from a fixed word list with a first-seen counter (never a hash of the
  original). Leading spaces are kept.
- Long runs of thinking deltas are merged: the first six and the last two deltas of a
  block stay as separate events, and the deltas between them are merged in groups of
  up to 32. Token counts in usage are the capture's own, so they do not match the
  shortened text.
- The tool name `add` and its arguments come from the synthetic request schema, not
  from any real data.
- The model name is an allowlisted local model name.

The fixtures hold no credential, account value, host name, path or user text. They
are covered by `make secret-scan` and `make content-scan`.
