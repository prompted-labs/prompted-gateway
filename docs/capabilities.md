# Capabilities

This page lists how the gateway handles each Anthropic Messages feature on each route. The README has a short version of this table.

## Status words

- **Genuine.** The upstream does the work. The gateway passes the request through.
- **Degrade with disclosure.** The gateway does a reduced version of the work, and the response or the log says so.
- **Typed error.** The gateway refuses the request with an error. It sends nothing upstream for that item.

Each route column shows the status for that route. Where a note differs by route, the note says which route it applies to. **Not applicable** means the case does not arise on that route. **Not observed live** means the ChatGPT reply for that case did not appear in the live runs. The row comes from the code and offline tests.

## Routes

| Item | Ollama route | ChatGPT route | What to expect |
|---|---|---|---|
| `count_tokens` | Degrade with disclosure | Degrade with disclosure | The count is an estimate. The response has a header named `x-prompted-gateway-token-count`, and its value is `estimate`. |
| Forced `tool_choice` | Degrade with disclosure | Genuine | Ollama: the gateway forwards the field. The model may ignore the forced choice. ChatGPT: the gateway forwards a required choice and a named tool. In one test, a required choice with the default effort returned a tool call with no reasoning. |
| `cache_control` markers | Degrade with disclosure | Degrade with disclosure | The gateway strips the markers. Token counts come from the upstream. In the ChatGPT live runs, the upstream reported 0 cached tokens in every step. |
| Citations | Typed error | Typed error | The request is refused. |
| PDF `document` blocks | Typed error | Typed error | The request is refused. Send the text as a text block. |
| Text `document` blocks | Degrade with disclosure | Degrade with disclosure | The gateway inlines the text into the prompt. |
| URL images | Typed error | Typed error | The request is refused. Send the image as base64. |
| Base64 images | Genuine | Genuine | Ollama: works on models with the vision capability. A request for a model without vision is refused. ChatGPT: the gateway passes the image as an image part. |
| Streamed `error` events | Degrade with disclosure | Genuine | Ollama: the gateway emits an error event when the upstream output is cut short or a size cap is reached. ChatGPT: a failure event that comes before any output becomes an error response. |
| Thinking `signature` | Degrade with disclosure | Degrade with disclosure | Ollama: thinking is not signed, and no tamper-proof value is produced. Claude Code replays earlier thinking blocks, and the gateway removes them before the request reaches Ollama. ChatGPT: reasoning is kept as an opaque value tied to its model. In the live Claude Code session each value was 7,347 to 8,381 characters, and Claude Code kept it in the session history. Reasoning is not replayed, and reasoning is not carried across turns on this route. Thinking blocks from earlier turns are dropped on the next request. The gateway has not shown that the service accepts reasoning sent back. |
| Thinking when not requested | Degrade with disclosure | Genuine | Ollama: the gateway hides thinking blocks. The upstream still spends tokens on thinking, and the counts include them. ChatGPT: no reasoning is requested. Reasoning items the service returns anyway are dropped, never shown. |
| `budget_tokens` | Degrade with disclosure | Degrade with disclosure | The gateway does not enforce the budget. ChatGPT: the budget is mapped to an effort band. With no budget, `output_config.effort` is sent as `low`, `medium`, `high`, `xhigh` or `max`, each as given. An absent effort is sent as `medium`. A word the gateway does not know is also sent as `medium`, and the gateway logs a `warn_unknown_effort` warning with the word. The levels come from OpenAI's published model list. In the live runs, only `low` was seen accepted by name. |
| Tool input JSON while streaming | Degrade with disclosure | Genuine | Ollama: the JSON may arrive in one piece, not in parts. ChatGPT: argument fragments are relayed as they arrive. |
| Tool ids | Degrade with disclosure | Degrade with disclosure | Ollama: the gateway passes the call ids that Ollama returns, unchanged. ChatGPT: the `tool_use` id is the upstream call id, passed unchanged. The upstream's item id is not carried. In one live Claude Code session, the service gave no rejection for replayed tool calls that carried no item id. |
| `tool_result.is_error` | Genuine | Degrade with disclosure | Ollama: the gateway passes the field through. ChatGPT: the flag is dropped and the result text is sent. |
| `temperature`, `top_p`, `top_k` | Genuine | Degrade with disclosure | Ollama: the gateway passes the values through. The checks did not measure whether the output repeats at temperature 0, so the gateway does not promise it. ChatGPT: the values are not sent, because the route takes none of them. |
| `max_tokens` | Genuine | Degrade with disclosure | Ollama: a small limit can return an empty answer from a thinking model. See the README troubleshooting section. ChatGPT: the value is not sent. The gateway enforces it only on non-streamed replies. The cut is approximate, and the reported usage can be larger than the limit. |
| `stop_sequences` | Degrade with disclosure | Degrade with disclosure | Model dependent on Ollama. For gemma4:e2b, Ollama 0.40.20 did not honour the sequences, and Ollama 0.40.22 stopped the output at them in one live check. The client cannot tell that stop from a natural end. The gateway enforces the sequences only on non-streamed responses. Claude Code streams, so they are not enforced there. The ChatGPT route does not send them, and enforces them only on non-streamed responses. Neither route promises the behaviour on streamed replies. |
| Assistant prefill | Degrade with disclosure | Degrade with disclosure | Model dependent on Ollama. qwen3:4b continued the supplied text. gemma4:e2b ignored it. ChatGPT: the assistant turn is sent as a normal assistant message. In one sample, the model did not continue it. |
| Server tools | Typed error | Typed error | The request is refused. |
| `metadata`, `user`, `context_management` | Degrade with disclosure | Degrade with disclosure | Ollama: the gateway passes the fields through. Whether Ollama honours them was not verified. ChatGPT: the fields are dropped and never forwarded. |
| Message batches | Genuine | Genuine | Results are held in memory. A restart loses them. |
| Upstream unavailable | Typed error | Typed error | The gateway returns a fixed error message. Ollama: check that the Ollama daemon runs at `GATEWAY_OLLAMA_BASE_URL`. ChatGPT: the fixed messages are listed in the README under ChatGPT errors. |
| Context overflow | Degrade with disclosure | Typed error | Ollama: when the model is loaded and the estimate exceeds its context, the gateway returns `capability_rejected: prompt_too_long` before any model call. Otherwise the gateway logs a warning only. ChatGPT: the service's context-length error is returned as `prompt_too_long`. Not observed live. |
| Model without chat or without tools | Typed error | Genuine | Ollama: the gateway refuses the request before any model call, when it knows the model's capabilities. ChatGPT: not applicable. The route has no such check. |
| Expired or unusable login | Genuine | Typed error | Ollama: not applicable. Ollama needs no login. ChatGPT: an expired login is answered with a fixed message that names the remedy. No request is sent. Not observed live. |
| Plan limit | Genuine | Typed error | Ollama: not applicable. Ollama has no plan limit. ChatGPT: a rate-limit error. The `retry-after` value is included when the service gave a whole number of seconds. Not observed live. |

## Evidence

- Stop sequences and assistant prefill on Ollama were measured with the local daemon on qwen3:4b and gemma4:e2b. Both results depend on the model.
- The ChatGPT rows come from the route's capability table in the code, from four live test runs, and from one Claude Code CLI 2.1.346 session. All of them used one account, on 2026-12-14. The test runs sent fixed test requests with a test runner. The session ran a tool loop over several turns, with 21 requests in total. A row that says "not verified" or "not observed live" was not observed in these runs.
- The Ollama stop-sequence and prefill rows also come from the live session on daemon 0.40.22. Those checks sent requests through the gateway with a script. They did not run through Claude Code.
- The other statuses come from the code and the offline tests. The client checks, and the Ollama Claude Code session, ran with Claude Code CLI 2.1.346 only.

## Known gaps

- Stop sequences are not enforced on streamed responses on either route. Enforcing them is not part of this release.
- The gateway does not check the thinking text it receives. It returns the text the upstream sent.
- On the ChatGPT route, replay of reasoning items was not observed in the live runs, so replay stays off.
- The ChatGPT route has been tested with the test runner and with one Claude Code CLI session, on one account. IDE extensions and the desktop app have not been tested.
