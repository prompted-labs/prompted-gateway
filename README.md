# PromptEd Gateway

PromptEd Gateway lets Claude Code use two model backends through one local address. The backends are Ollama, which runs on your machine, and ChatGPT, which uses your existing ChatGPT login. The ChatGPT route is unofficial: read [Notices](#notices) before you use it. Claude Code keeps using the Anthropic Messages API. The gateway picks the backend from the model name in each request. You write the mapping in an alias table.

```
Claude Code ──▶ gateway ──┬──▶ Ollama daemon (local)
                          │
                          └──▶ ChatGPT (Codex login)
```

## Status

The client checks ran Claude Code CLI 2.1.346 against a local Ollama daemon, with qwen3:4b and gemma4:e2b. They made no ChatGPT calls. Verified with the CLI only. On 2026-12-14, one live Claude Code CLI 2.1.346 session ran through the Ollama route against daemon 0.40.22, with qwen3:4b. It ran a multi-step tool loop and a second turn that replayed earlier turns. It also completed the `claude -p` command from step 5. The session met every check for this route. This is one session on one machine. IDE extensions and the desktop app were not checked.

The ChatGPT route was tested with a test runner that sends fixed requests. The test ran four times on one account. The first three runs ended early on an unusable model id, then on replies the gateway's transport did not accept. The fourth run returned real replies: four model ids answered a short ping, and six test steps completed. On 2026-12-14, one live Claude Code CLI 2.1.346 session also ran through the ChatGPT route, on one account. It sent 21 requests to the service, and every one returned 200. That is an observation of no rejection on this account at this time. It is not a statement that the service accepts or approves this use. IDE extensions and the desktop app are not tested.

The Docker image ran with an Ollama-only alias table on Docker Desktop for macOS. It has not run on Docker Engine for Linux.

## Before you start

### Notices

- **Ollama.** The gateway holds no credential for Ollama. An Ollama address that is not local, and any Ollama `:cloud` model, may send content off the machine.
- **ChatGPT.** The ChatGPT route is unofficial, and it may stop working at any time. It uses the login file that `codex login` writes, and it sends your prompts to OpenAI. Requests use your ChatGPT plan's usage and can count against its limits. How much is not known. The gateway did not establish whether the terms that apply to your plan allow this use. Checking those terms is your job. The service may limit or suspend your account, and the gateway cannot prevent that. You accept the account risk.
- **Reads only.** The gateway reads the Codex login file. It never writes that file, never refreshes it, and never calls an OpenAI login endpoint.
- **No affiliation.** This project is not affiliated with or endorsed by OpenAI, Anthropic or Ollama.

### Decision

Use Ollama only for a first run. Add the ChatGPT route later, when you accept the account risk.

| Option | When to use it |
|---|---|
| Ollama only (recommended) | You want a local model and no account risk. |
| Ollama and ChatGPT | You have a Codex login and accept the account risk. |

When the ChatGPT route is not in the alias table, the gateway does not open the Codex login file.

### Requirements

- Go 1.26.12, the toolchain named in the `toolchain` line of `go.mod`.
- Ollama. The checks used daemon version 0.40.20. The live Claude Code session used 0.40.22.
- Claude Code 2.1.324 or later for alias names that start with `claude-`. The checks used 2.1.346.
- Docker, only if you run the image. The container check used Docker 29.7.2 with Docker Desktop on macOS.
- For the ChatGPT route, you need a login created with `codex login` that uses your ChatGPT account. The gateway refuses a login whose mode is not `chatgpt`.

### Glossary

- **Route.** The backend a request goes to: Ollama or ChatGPT.
- **Upstream.** Another name for the backend. The gateway has two upstreams.
- **Alias.** A model name you choose. Each alias names one upstream and one model.
- **Alias table.** The JSON file that holds your aliases. The gateway reads it once at startup.
- **Native name.** The upstream's own model name, written as `ollama/<model>`. Only kinds listed in the `native` field accept this form.
- **Mode 1.** A request sends a key you configured with `GATEWAY_API_KEYS`.
- **Bearer-token passthrough (Mode 2).** A request sends a bearer token with no configured key. The token is either 40 or more characters from letters, digits, `.`, `_` and `-`, or it starts with an OAuth-style prefix. The gateway checks only that shape. It does not check the token with anyone. The gateway's error messages call this bearer-token passthrough.
- **Loopback.** An address that only this machine can reach. The loopback addresses are `127.0.0.0/8` and `::1`. A `Host` header may name `localhost`. For `GATEWAY_ADDR`, write a literal address such as `127.0.0.1`. The gateway treats the name `localhost` there as non-loopback. With a ChatGPT alias it stops at startup.
- **Host and Origin headers.** Request headers that name the address the caller used and the web page that sent the request. Browsers send an Origin header.
- **Codex login file.** The `auth.json` file that `codex login` writes in the Codex home folder.

## Set up

### 1. Run Ollama and pull a model

```bash
ollama pull <ollama-model>
```

Set `OLLAMA_CONTEXT_LENGTH` to 64000 or more in the environment of the Ollama daemon. The gateway cannot set this value. See [Context window](#context-window).

### 2. Create the alias table

The alias file must not be writable by its group or by others. `chmod 600` meets that rule.

macOS:

```bash
mkdir -p "$HOME/Library/Application Support/prompted-gateway"
cp aliases.example.json "$HOME/Library/Application Support/prompted-gateway/aliases.json"
chmod 600 "$HOME/Library/Application Support/prompted-gateway/aliases.json"
```

On Linux, the default path is `~/.config/prompted-gateway/aliases.json`. When `XDG_CONFIG_HOME` is set, the default path is `$XDG_CONFIG_HOME/prompted-gateway/aliases.json`. Create the folder and the file the same way as on macOS.

The gateway reads the default path without any variable. Set `GATEWAY_ALIAS_FILE` only when the file is at another path. Then edit the file:

- Replace each `<ollama-model>` with a model you pulled.
- Replace `<chatgpt-model>` with a model name your ChatGPT account can use, or delete the ChatGPT alias. The ChatGPT route is on when the table has a ChatGPT alias or lists `chatgpt` in `native`. Remove both to keep it off.
- Keep the placeholder markers out of the file. The gateway refuses any `<` or `>` in a name or model value.

Do not name an alias after a Claude model, such as `claude-opus-5-5`. Claude Code applies that model's context window to requests sent under that name. The gateway does not stop you. The example names `claude-pgw-local`, `claude-pgw-haiku` and `claude-pgw-chatgpt` are safe.

The alias table has this shape:

```json
{
  "version": 1,
  "native": ["ollama"],
  "aliases": [
    { "name": "claude-pgw-local", "upstream": "ollama", "model": "<ollama-model>" }
  ]
}
```

The `native` field lets a request use `ollama/<model>` without an alias. Adding `chatgpt` to `native` turns on the ChatGPT route, and startup then opens the Codex login file.

### 3. Set the gateway variables

`.env.example` lists every variable the gateway reads. The gateway reads them from the process environment, not from a `.env` file.

| Variable | Default | Meaning |
|---|---|---|
| `GATEWAY_ADDR` | `127.0.0.1:8080` | Listen address. The Docker image sets `0.0.0.0:8080`. |
| `GATEWAY_LOG_LEVEL` | `info` | `debug`, `info`, `warn` or `error`. |
| `GATEWAY_RATE_LIMIT_RPM` | `1000` when unset or 0 | Requests per minute. A negative value disables the limit. |
| `GATEWAY_API_KEYS` | empty | Comma-separated Mode 1 keys. |
| `GATEWAY_ALLOW_NONLOOPBACK` | empty | Set to `1` to allow a non-loopback address with at least one key. Bearer-token passthrough is off when it is set. |
| `GATEWAY_ALIAS_FILE` | `<user config folder>/prompted-gateway/aliases.json` | Path of the alias table. |
| `GATEWAY_OLLAMA_BASE_URL` | `http://127.0.0.1:11434` | Address of the Ollama daemon. |
| `GATEWAY_COMMIT_DEADLINE_SECONDS` | `45` | Streamed responses only. Integer from 5 to 240. |
| `CODEX_HOME` | `~/.codex` | Codex home folder. Must be an absolute path. Read only by the ChatGPT route. |

The commit deadline is how long the gateway waits for the upstream's first event on a streamed response. If the wait runs longer, the gateway sends a 200 status. A later failure then arrives inside the stream. The default of 45 seconds is a starting value. It has not been measured across models. On the ChatGPT route, a value above 120 has no effect, because the 120 second first-event timeout fires first.

### 4. Start the gateway

```bash
go build -o gateway ./cmd/gateway
./gateway
```

A successful start writes one `startup_inventory` line to the log. The line lists the enabled upstreams, the alias count, the listen address, the accepted auth modes, the Codex home folder or `disabled`, and the build version. It also gives `mode2_off_reason`: `none`, `opt_in` (when `GATEWAY_ALLOW_NONLOOPBACK=1`) or `nonloopback_with_keys`. It never writes a key value.

`version` is the value stamped into the binary at link time. A build made without `VERSION=` (a plain `go build`, or `make build` with no `VERSION`) reads `dev`. A release build sets it with `make build VERSION=<tag>`. The line does not record the commit. `alias_file` is the path of the alias file the gateway read. It can contain your home folder path, so check a log line before you share it.

Startup checks run in this order:

```
env ──▶ alias table ──▶ exposure rule ──▶ Codex login file ──▶ listen
```

Each refusal stops startup before the gateway listens. The exit codes are in [Troubleshooting](#troubleshooting).

### 5. Point Claude Code at the gateway

```bash
export ANTHROPIC_BASE_URL=http://127.0.0.1:8080
export ANTHROPIC_AUTH_TOKEN=<token-of-40-or-more-characters>
export ANTHROPIC_MODEL=claude-pgw-local
export ANTHROPIC_DEFAULT_OPUS_MODEL=claude-pgw-local
export ANTHROPIC_DEFAULT_SONNET_MODEL=claude-pgw-local
export ANTHROPIC_DEFAULT_HAIKU_MODEL=claude-pgw-haiku
export ANTHROPIC_DEFAULT_FABLE_MODEL=claude-pgw-local
export CLAUDE_CODE_MAX_CONTEXT_TOKENS=64000
claude -p "Hello, what is 17 times 23?"
```

Set these rules:

- Set `ANTHROPIC_AUTH_TOKEN`. Do not set `ANTHROPIC_API_KEY`. Claude Code sends `ANTHROPIC_API_KEY` in the `x-api-key` header, and a gateway with no configured key refuses it.
- With no configured key, the token must be 40 or more characters. The check used a 40 character token, which the gateway accepted, and a 39 character token, which it refused. A short placeholder token gets 401.
- With a configured key set, use that key as the token value. A key on a non-loopback address must be at least 32 characters.
- Set the model variables to aliases from your table. This keeps the main session, the helper subagents and the background calls on your aliases.
- `CLAUDE_CODE_MAX_CONTEXT_TOKENS` must match the smallest context window of the models the session uses. See [Context window](#context-window).
- Background tasks use the main model unless `ANTHROPIC_DEFAULT_HAIKU_MODEL` is set. The block above sets it to `claude-pgw-haiku`. A thinking model spends hidden thinking time on these calls. In one live session, a background call on qwen3:4b reached its first substantive event at about 45 seconds, which is the default commit deadline. When a small model that does not think by default is installed, point `ANTHROPIC_DEFAULT_HAIKU_MODEL` at an alias for it.
- If your shell sets `HTTP_PROXY` or `HTTPS_PROXY`, also set `NO_PROXY=127.0.0.1,localhost`. Without it, Claude Code sends requests for the gateway address to the proxy. In the live check, a proxy that refused the gateway address ended the session with `Failed to authenticate. API Error: 403`.

To show your aliases in the Claude Code model picker, set `CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY=1`. Claude Code keeps only model ids that contain `claude` or `anthropic`. That is why the example aliases start with `claude-`. With `-p`, Claude Code printed `[claude-code:unrecognized_model]` on stderr for the ChatGPT alias on every run in the live session. The replies in that session were not affected.

#### Built-in Claude model ids

Some Claude Code requests use Claude's own model ids. The checks recorded these ids from Claude Code 2.1.346:

```
claude-haiku-5-5
claude-sonnet-5-5
claude-opus-5-5
claude-fable-5-2
```

The example alias table has no alias with these names. The gateway answers 404 for a request that uses one, and the log names the id once. To route one, add an alias with that exact name. Then Claude Code applies that Claude model's context window to those requests.

With only `ANTHROPIC_MODEL` set, a session can send these ids. The test session set only `ANTHROPIC_MODEL`. Its `--model` values `haiku`, `sonnet`, `opus` and `fable` each sent a built-in id that got 404, and the run stopped. The five model variables in step 5 produced no built-in id 404 in any session. Verified with the CLI only. In the live interactive session, background calls used `claude-pgw-haiku` and returned 200.

### 6. Turn on the ChatGPT route (optional)

Do this only if you accept the account risk in [Notices](#notices).

1. Sign in with ChatGPT. Run `codex login` and choose the ChatGPT sign-in. The gateway reads `auth.json` in the Codex home folder. That folder is `~/.codex` unless `CODEX_HOME` is set.
2. Check the file. It must be a regular file that you own, with mode `0600` or stricter. The gateway reads the file and never writes it.
3. Add a ChatGPT alias to the alias table:

```json
{ "name": "claude-pgw-chatgpt", "upstream": "chatgpt", "model": "<chatgpt-model>" }
```

4. Start the gateway again. Startup reads the login file. A file that fails a check stops startup with exit code 2. See [Startup refusals](#startup-refusals).
5. Point Claude Code at the ChatGPT alias. Run this block in the same shell as step 5, after it. It replaces the Ollama aliases for that shell.

   ```bash
   export ANTHROPIC_MODEL=claude-pgw-chatgpt
   export ANTHROPIC_DEFAULT_OPUS_MODEL=claude-pgw-chatgpt
   export ANTHROPIC_DEFAULT_SONNET_MODEL=claude-pgw-chatgpt
   export ANTHROPIC_DEFAULT_HAIKU_MODEL=claude-pgw-chatgpt
   export ANTHROPIC_DEFAULT_FABLE_MODEL=claude-pgw-chatgpt
   export CLAUDE_CODE_MAX_CONTEXT_TOKENS=64000
   ```

   With the haiku variable on the ChatGPT alias, background calls also go to the ChatGPT route, and they use your plan's usage.

6. Send one request, for example `claude -p "Hello, what is 17 times 23?"`. A reply means the route works.

The gateway sends each ChatGPT request to one fixed host over HTTPS.

## Behaviour and limits

### Short table

Each item has one of three statuses. Genuine means the upstream does the work. Degrade with disclosure means the gateway does a reduced version and the response says so. Typed error means the gateway refuses the request with an error.

| Item | Ollama route | ChatGPT route |
|---|---|---|
| Citations, PDF documents | Typed error. | Typed error. |
| URL images | Typed error. Send base64. | Typed error. Send base64. |
| Text documents | Degrade with disclosure. The text is inlined. | Degrade with disclosure. The text is inlined. |
| Prompt caching markers | Degrade with disclosure. Markers are stripped. | Degrade with disclosure. Markers are stripped. |
| Token counts from `count_tokens` | Degrade with disclosure. The count is an estimate. | Degrade with disclosure. The count is an estimate. |
| Thinking when not requested | Degrade with disclosure. Thinking blocks are hidden. Tokens are still spent. | Genuine. Reasoning the service returns anyway is dropped, never shown. |
| Thinking from earlier turns | Degrade with disclosure. Claude Code sends earlier thinking blocks back, and the gateway removes them before the request reaches Ollama. | Degrade with disclosure. Thinking blocks from earlier turns are dropped on the next request. Each one was 7,347 to 8,381 characters in the live session. |
| Forced tool choice | Degrade with disclosure. The model may ignore the choice. | Genuine. |
| Stop sequences | Degrade with disclosure. Model dependent. See [Stop sequences and prefill](#stop-sequences-and-prefill). | Degrade with disclosure. Not sent to the service. Enforced only on non-streamed replies. |
| Assistant prefill | Degrade with disclosure. Model dependent. See [Stop sequences and prefill](#stop-sequences-and-prefill). | Degrade with disclosure. In one sample, the model did not continue the supplied text. |
| `max_tokens` | Genuine. | Degrade with disclosure. Not sent to the service. Enforced only on non-streamed replies. The cut is approximate, and the reported usage can be larger than the limit. |
| Sampling (`temperature`, `top_p`, `top_k`) | Genuine. | Degrade with disclosure. Not sent. The route takes none of these fields. |

The full table, with one row for each item, is in [docs/capabilities.md](docs/capabilities.md).

### ChatGPT route

**Identity.** The gateway sends `User-Agent: prompted-gateway/<version>` with each ChatGPT request. It also sends the access token and the account id from your login file, as the service needs them. No header the gateway sets names Codex, and the gateway makes no claim about a client name or client version other than its own. It reads the Codex login file read-only. It does not read the service's Codex-named response headers. In the fourth test run, on one account at one time, the service returned streamed replies with no identity, rate, quota or credential rejection. That is an observation of no such rejection. It is not a statement that the service accepts or approves this gateway. It says nothing about other accounts, models, times or longer use.

**Reasoning.** The gateway keeps reasoning items from the service as opaque values tied to the model that produced them. In the live Claude Code session, each value was 7,347 to 8,381 characters. Claude Code keeps these values in the session history and sends them back in later requests. The gateway drops them on the next request. The live session showed the service returning encrypted reasoning items while replay was off. The gateway has not shown that the service accepts reasoning items sent back. Reasoning is not carried across turns on this route.

**Reasoning effort.** A `thinking.budget_tokens` value picks the effort: below 8,192 is `low`, below 24,576 is `medium`, and anything higher is `high`. With no budget, the gateway sends `output_config.effort` as given when it is `low`, `medium`, `high`, `xhigh` or `max`. An absent effort is sent as `medium`. A word the gateway does not know is also sent as `medium`, and the gateway logs a `warn_unknown_effort` warning that carries the word and the request id. The list of levels comes from OpenAI's published model list. In the live runs, only `low` was seen accepted by name.

**Limits seen in the live runs.**

- Stop sequences and `max_tokens` are enforced only on non-streamed replies. Claude Code streams, so they are not enforced there.
- A forced tool choice returned a tool call with no reasoning in one test.
- The fourth test run showed no identity, rate, quota or credential rejection in any ping or step. The Claude Code session showed none in its 21 requests. Both are observations on this account at this time.
- The live runs used one account. The effect on your plan's usage is not known.
- Not tested: IDE extensions, the desktop app, streamed `error` events, context overflow, a plan limit, and streams longer than the test streams.

### Context window

- Set `OLLAMA_CONTEXT_LENGTH` to 64000 or more in the Ollama daemon's environment. Ollama's own default is smaller on machines with less than 24 GiB of video memory. That figure is not a measurement from the checks. The live check ran on a machine where Ollama's default context was 262144, so it did not test that statement.
- Set `CLAUDE_CODE_MAX_CONTEXT_TOKENS` to the same value. The check showed Claude Code reporting a 64k window for an alias with this variable set.
- Without that variable, Claude Code assumes a 1 million token window for an id it does not recognize. It then does not compact the conversation before Ollama truncates it.
- The gateway cannot set `OLLAMA_CONTEXT_LENGTH`. It checks the context of a loaded model before each request. When the request is too large, the gateway returns `capability_rejected: prompt_too_long` before any model call. Claude Code reads that message and compacts.
- When the model is not loaded, the gateway cannot check the context before the call. In that case it logs one warning, `ollama_truncation_suspected=true`, when the upstream reports less than half of the gateway's input estimate, and that estimate is above 4096 tokens. The request is not refused.
- For the ChatGPT alias, the live session used `CLAUDE_CODE_MAX_CONTEXT_TOKENS=64000`, and Claude Code showed a 64k window. The docs do not state the context window of the service's model, and the checks did not measure it. The value 64000 is the one the check used, not a verified limit for that model.
- The memory cost of a 64000 token window was not measured in this run.

### Rate limit

The rate limit is shared by all callers. The limit runs before authentication, so a request refused with 401 still counts against it. Requests that a browser page sends to the gateway port use the same limit. On a non-loopback bind, any peer that can reach the port can use up this shared allowance, because unauthenticated requests count against it. When the limit is used up, the gateway returns 429 to new requests.

Failed authentication has its own limit, per source address. After 5 failed authentication attempts from one source, the gateway answers each further failure with 429 `rate_limit_error` and the message `too many failed authentication attempts`, instead of 401. The allowance refills at one attempt every 10 seconds. A request that authenticates does not count.

`POST /v1/messages/count_tokens` has a separate fixed limit of 600 requests per minute. It is not configurable and does not use the shared allowance.

### Token counts

`POST /v1/messages/count_tokens` returns an estimate. The response carries the header `x-prompted-gateway-token-count: estimate`. Claude Code uses these counts to decide when to compact.

### Thinking text

- Thinking text is what the upstream returned. The gateway does not check it at runtime.
- Some models think by default. They spend tokens on thinking even when the request turns thinking off. The gateway hides those thinking blocks. The token counts still include them.

### Stop sequences and prefill

These two items depend on the model. The gateway does not promise either one.

- **Assistant prefill.** qwen3:4b continued the text the request supplied. gemma4:e2b ignored it.
- **Stop sequences.** The gateway enforces them only on non-streamed responses. Claude Code streams, so the gateway does not enforce them for Claude Code. For gemma4:e2b on Ollama daemon 0.40.20, the daemon did not honour them. On daemon 0.40.22, one live check saw the daemon stop the output at the sequence, in both streamed and non-streamed modes. The client cannot tell that stop from a natural end. For qwen3:4b, the daemon stopped inside the thinking text and returned an empty answer.

### Fields the gateway does not forward

- **ChatGPT route.** The gateway never sends `truncation`, `service_tier`, `container`, `metadata`, `user` or `context_management`. It drops them. A request that carries `mcp_servers` gets a typed error.
- **Ollama route.** The gateway emits a streamed `error` event when the output is cut short or a size cap is reached. It does not enforce `budget_tokens`. Tool input JSON may arrive in one piece while streaming, not in parts. Tool ids are the daemon's own `call_` ids, passed unchanged.

The gateway has no step that removes the attribution text Claude Code adds to a request.

### Batches

- Batch results are held in memory. A restart loses them.
- API keys are not tenants. Batch list, results and cancel are shared among all key holders. Any caller that passes the access checks can read every batch. That includes batches that used the ChatGPT route.
- Batch items run on the same access rules as a normal request. A ChatGPT item fails with `route_forbidden` when the request that created the batch did not pass those rules.

### Access rules

A request must pass one of two checks. A configured key always passes. Otherwise, a bearer token passes only when the request meets every rule below.

```
request
  │
  ├─ configured key matches? ──yes──▶ served, any route
  │ no
  ├─ no bearer token of the right shape? ──yes──▶ 401
  ├─ bearer-token passthrough off? ──yes──▶ 401
  ├─ Origin, proxy header or bad Host? ──yes──▶ 401
  │ no
  ├─ Ollama route ──▶ served
  └─ ChatGPT route ─┬─ loopback peer and matching port ──▶ served
                    └─ otherwise ──▶ 403
```

- **Bearer-token passthrough is off** when the gateway listens on a non-loopback address with at least one key, or when `GATEWAY_ALLOW_NONLOOPBACK=1`.
- **A bad Host header** is any name other than `localhost`, a loopback IPv4 address written in dotted form, or `[::1]`. An empty Host header is also bad.
- **The peer must be loopback** for the ChatGPT route. The port in the Host header must match the gateway's own port.
- A 401 means the credential was not accepted. A 403 means the credential was accepted, but the route is closed to that caller.

Bearer-token passthrough is exposure reduction. It is not authentication. On a loopback address, any other user on this machine can send a request that passes these rules.

### Exposure rules at startup

| Setup | Result |
|---|---|
| Loopback address, default | Starts. Bearer-token passthrough is on. |
| Non-loopback address, Ollama only, no keys | Starts with a warning. Bearer-token passthrough is on. Anyone who can reach the port can use the Ollama route. |
| Non-loopback address, at least one key of 32 or more characters | Starts. Bearer-token passthrough is off. |
| Non-loopback address, any key shorter than 32 characters | Stops with exit code 4. |
| `GATEWAY_ALLOW_NONLOOPBACK=1` with no key | Stops with exit code 4. |
| Non-loopback address with the ChatGPT route enabled, unless a key is set and `GATEWAY_ALLOW_NONLOOPBACK=1` | Stops with exit code 4. |

## Docker

The image runs as user 65532. It contains no secret and no Codex login file. ChatGPT is not supported in the image. A ChatGPT alias stops startup with exit code 4 before the gateway listens. With keys and the opt-in set, the same alias stops startup with exit code 2, because the image has no Codex login file.

Build the image:

```bash
make docker-build
```

Run it with an Ollama-only alias table. Make `aliases.json` in the current folder from the example: run `cp aliases.example.json aliases.json`, replace each `<ollama-model>` with a model you pulled, and delete the ChatGPT alias. The run line mounts that file at `/etc/prompted-gateway/aliases.json`, which is where the image looks for it, because the image sets `GATEWAY_ALIAS_FILE` to that path. This run line matches the one the container check used, without the `-d` and `--name` flags:

```bash
chmod 0644 aliases.json
docker run \
  -p 127.0.0.1:8080:8080 \
  -e GATEWAY_OLLAMA_BASE_URL=http://host.docker.internal:11434 \
  -v "$PWD/aliases.json:/etc/prompted-gateway/aliases.json:ro" \
  prompted-gateway:<version>
```

Rules for the container:

- **Publish on host loopback only.** Keep `-p 127.0.0.1:8080:8080`. Publishing on all interfaces lets any network client that sends a loopback Host header use your local Ollama.
- **Do not use `--network host`.** It exposes the container's `0.0.0.0` bind on every host interface.
- **A reverse proxy on the same host must use keys.**
- **The alias file must be readable by user 65532.** Mode `0644` works. The file must not be writable by its group or by others.
- **A key turns off the keyless example on a non-loopback bind.** With `GATEWAY_API_KEYS` set in the container, bearer-token passthrough is off. Send the configured key as the token. The keyless token example stops working.

`127.0.0.1` inside the container is the container itself. Use `http://host.docker.internal:11434` for Ollama on the host.

- **Docker Desktop for macOS.** The check reached an Ollama daemon that listened on `127.0.0.1:11434` only.
- **Docker Engine on Linux.** Not verified. The `--add-host=host.docker.internal:host-gateway` option was not tested. A daemon that listens on loopback only may not be reachable there.

The container logs `warn_egress` and `warn_exposure` in the default setup. This is expected. The container listens on all interfaces, and it reaches Ollama through a name that is not loopback.

## Troubleshooting

### Startup refusals

Each refusal names the variable or the file, the rule that failed and the fix. It never prints a key value.

| Exit code | `reason=` | Cause and fix |
|---|---|---|
| 1 | `listen` | The address is in use or invalid. Change `GATEWAY_ADDR`. |
| 2 | `chatgpt_store` | The ChatGPT route is enabled and the Codex login file failed a check. The file must be a regular file that you own, with mode `0600` or stricter. If the file is missing or invalid, run `codex login`. Then start the gateway again. |
| 3 | `env_invalid` | A variable has a value the gateway does not accept. The message names the variable. |
| 3 | `alias_path_unresolvable` | No default config folder was found. Set `GATEWAY_ALIAS_FILE`. |
| 3 | `alias_table` | The alias file is missing, unreadable, writable by its group or others, too large, or invalid. The message names the rule and the fix. A missing file message gives the copy and `chmod` commands. |
| 4 | `exposure` | The listen address, the keys or the ChatGPT route break an [exposure rule](#exposure-rules-at-startup). The message gives `exposure_rule`: `chatgpt_nonloopback`, `optin_without_key`, `short_key` or `bind_mismatch`. |

Exit code 2 covers only the ChatGPT route. A gateway with only the Ollama route does not open the Codex login file.

### Errors a client sees

| Error | Meaning | Fix |
|---|---|---|
| 401 `authentication_error` | The credential was not accepted. The message names the reason. | Use one of the messages below. |
| 403 `permission_error` | The credential was accepted, but this route is closed to the caller. | Use one of the messages below. |
| 404 `not_found_error` | The model name is not an alias, and not a native name the gateway accepts. | Add an alias with that exact name, or check `GET /v1/models`. The list shows aliases only. |
| 400 `invalid_request_error` | The model name has characters outside printable ASCII, or it is longer than 128 bytes. | Use a name made of printable ASCII characters. |
| `capability_rejected: prompt_too_long` | The request is larger than the model's context window. | Raise `OLLAMA_CONTEXT_LENGTH`, or let Claude Code compact the session. |
| 401 with the text `ChatGPT login expired; run the Codex CLI to refresh it, then retry` | The ChatGPT login has expired. | See [Expired ChatGPT login](#expired-chatgpt-login). |

The 401 messages, quoted from the gateway:

| `auth_reject_reason` | Message |
|---|---|
| `missing` | This request carried no credential; send a configured gateway API key in the x-api-key header or as the bearer token, or call from this machine with a bearer token of 40 or more characters. |
| `unrecognized` | The credential was not accepted; send a configured gateway API key, or from this machine a bearer token of 40 or more characters (a short placeholder token is rejected). |
| `mode2_disabled` | Bearer-token passthrough is turned off for this gateway's current network configuration; send a configured gateway API key in the x-api-key header or as the bearer token. |
| `mode2_origin` | The request carries an Origin header, which marks it as coming from a browser page, so bearer-token passthrough is refused; send a configured gateway API key or call from a non-browser client. |
| `mode2_proxy_header` | The request carries proxy forwarding headers (Forwarded, X-Forwarded-*, X-Real-IP, Via or a similar client-address header), so bearer-token passthrough is refused; exclude this gateway address from your proxy (for example NO_PROXY=localhost,127.0.0.1) or send a configured gateway API key. |
| `mode2_host` | The Host header is not a loopback name, so bearer-token passthrough is refused; call the gateway as localhost or 127.0.0.1 with its own port from this machine, or send a configured gateway API key. |

The 403 messages, quoted from the gateway:

| `forbid_reason` | Message |
|---|---|
| `peer_not_loopback` | This model is served from a ChatGPT login that is only available to callers on this machine, and the request did not arrive from a loopback address; call from this machine or send a configured gateway API key. |
| `host_port_mismatch` | This model is served from a ChatGPT login that is only available when the request's Host port is the gateway's own listening port, and a port mapping or proxy has changed it; call the gateway on its own port or send a configured gateway API key. |

### ChatGPT errors

These messages come from the ChatGPT route. The gateway never sends the service's own error text to the client. The gateway log record for the request names the error class.

The live runs did not show a 401, 403, 429 or context-length reply. The meanings in this table come from public-source reading and offline tests.

| Status | Message | Meaning | What to do |
|---|---|---|---|
| 401 | `ChatGPT login expired; run the Codex CLI to refresh it, then retry` | The login token has expired, and a re-read found no newer token. | Follow [Expired ChatGPT login](#expired-chatgpt-login). |
| 401 | `The ChatGPT login file is missing or unusable; run codex login with ChatGPT, or check cli_auth_credentials_store, then retry` | The gateway cannot use the login file. It may be missing, have the wrong owner or mode, or hold a login that is not a ChatGPT login. | Check the file rules in [Startup refusals](#startup-refusals). Run `codex login` with ChatGPT. If the message stays, check `cli_auth_credentials_store` in your Codex settings. Then retry. |
| 403 | `ChatGPT refused the request (403); see the gateway log` | The service refused this request. The service's reply does not give a reason that the gateway can pass on. | Read the gateway log record for the request. Its `error_class` is `upstream_forbidden`. Do not retry in a loop. Wait, send one request, and if the refusal repeats, use an Ollama alias. No setting changes the identity the gateway sends. |
| 400 | `capability_rejected: thinking_signature` | This row applies only when reasoning replay is turned on. Replay is off in this release, so the row cannot occur now. | None needed while replay is off. |
| 400 | `ChatGPT rejected the request; see the gateway log` | The service refused the request with a 4xx status, or reported an unrecognised failure. The same text also appears when that failure is reported inside a stream that began with HTTP 200. | Check the model name in the alias table. Read the gateway log record for the request. |
| 429 | `ChatGPT plan limit reached` | The plan or credit limit for the account is used up. The same text also appears when the service reports that limit inside a stream that began with HTTP 200. | Wait, or use an Ollama alias. Check your ChatGPT plan. |
| 429 | `ChatGPT rate limited` | The service is rate limiting the account. The same text also appears when the service reports a rate limit inside a stream that began with HTTP 200. | Wait before you retry. |
| 502 | `ChatGPT upstream error` | The service returned a 5xx status, or reported an overload or unrecognised failure. The same text also appears when that failure is reported inside a stream that began with HTTP 200. | Wait and retry. If it persists, use an Ollama alias. |
| 502 | `ChatGPT is not reachable` | The gateway could not connect to the service. | Check the network connection from this machine. |
| 504 | `ChatGPT timed out` | A time limit ran out (connect, first event, idle or total). | Retry. If it persists, check the network connection. |

The 403 on this route is different from the 403 rows in [Errors a client sees](#errors-a-client-sees) and the access rules. Those 403 rows come from the gateway's own access checks, before any request reaches the service.

### Expired ChatGPT login

Claude Code shows `Please run /login` before this error. `/login` is Claude Code's own sign-in prompt. It does not refresh the ChatGPT login.

The gateway's message says to run the Codex CLI. The message for an unusable login file names `codex login`. The checks did not run that command.

1. Run `codex login`, the sign-in command named in the gateway's unusable-login message.
2. Wait 30 seconds. The gateway re-reads the login file at most once per 30 seconds.
3. Send the request again.

The gateway treats a token as expired 60 seconds before its stated expiry time. It retries a failed request once when the re-read token differs from the one that failed.

### Requests fail or streaming stalls

1. Check that the gateway runs and that Ollama answers at `GATEWAY_OLLAMA_BASE_URL`.
2. Check that the model in your alias is pulled in Ollama. The gateway does not check the model at startup, so a wrong model name fails at request time.
3. A model that has just loaded can take several seconds to answer. The first request after a load is the slowest. On the ChatGPT route, the gateway waits at most 120 seconds for the first event.
4. A small `max_tokens` can return an empty answer from a thinking model. In the container check, qwen3:4b returned an empty content list at `max_tokens` 64. It returned an answer at 1024. Raise the limit.
5. Check the Claude Code log for network errors.

### Logs

The gateway writes structured logs and redacts keys, tokens and account identifiers by default. Each request writes one request record. The record names the route the gateway chose, the model and the error class.

`upstream_attempts` in the request record counts the calls the gateway sent to the upstream. A request refused before anything was sent records 0 attempts and no `upstream_call` record. A ChatGPT request that gets a 401, then one retry with a re-read token, records 2 attempts and 2 `upstream_call` records.

A 401 that is retried is written as its own `upstream_call` record, with status 401, `error_class` `store_expired` and no time to first byte. Its `upstream_duration_ms` runs from that attempt's start to the retry's start, so it includes the login re-read.

**Where the log goes.** The gateway writes each log record as one line to its standard error stream, in Go's `slog` text format (`key=value` pairs). It writes nothing else to disk. It reads the alias file and the Codex login file, and it never writes to either. It keeps no log file, no request or response body, and no cache. Its batch store is in memory and ends when the process stops.

**Retention.** The gateway keeps no log files. Whoever runs it decides how long the standard error stream is kept. Your terminal, your service manager or your container log driver keeps it and rotates it. The gateway does not rotate anything.

The `seals_dropped` field, on `request` and `batch_item` records, is not populated yet. It reads `0` on every route, including routes that drop reasoning blocks. Do not use it as evidence that reasoning was or was not sent upstream.

The gateway does not send log records or telemetry to any outside service, and it has no exporter. Its only log output is standard error. Sending that output to a log service is your job. Requests that the gateway sends to Ollama or to ChatGPT are a separate matter.

## Live tests

Some tests call real upstreams. They run only with the build tag `live` and with `GATEWAY_LIVE_TESTS=1`. The switch is read only in test files. The tests are not part of `make check`.

## Running tests

```bash
make test
go test -race ./...
make check
make secret-scan
make supply-chain
```

- `make check` runs the format check, lint, vet, the test suite, a short fuzz run of the ChatGPT reasoning-item decoder (`make seal-fuzz`) and the content scan. It exits 0 when all pass.
- `make secret-scan` ends with `PASSED: zero real-credential hits` when no secret-shaped value is found in the source, build files, `docs/` and `testdata/`.
- `make content-scan` is a second, stricter credential scan over `docs/`, `testdata/`, `.env.example` and `aliases.example.json`. It ends with `PASSED: zero hits`.
- `make docker-context-check` plants credential-shaped files in a copy of the tree and checks that `.dockerignore` keeps them out of the Docker build context. It needs a Docker daemon.
- `make supply-chain` checks the module sums and runs a vulnerability scan. The scan tool is pinned by version.

## Architecture notes

- **Language.** Go. One binary, no CGO.
- **Upstreams.** A local Ollama daemon and the ChatGPT route, behind one interface.
- **Protocol.** HTTP/1.1, with server-sent events for streamed responses.
- **Logging.** Structured `slog` output, redacted by default.
- **Auth.** Two modes. Mode 1 is a configured key. Bearer-token passthrough (Mode 2) checks only the shape of a bearer token.
- **State.** Stateless, except for the in-memory batch store and the Codex login file, which the gateway reads at startup and when it re-reads an expired token.

## Development

- `cmd/gateway` is the binary. The packages under `internal/` hold the server, the auth modes, the alias table, the translation between the Anthropic and upstream wire formats, the two upstream adapters (`internal/upstream/ollama` and `internal/upstream/chatgpt`), the log redaction and the batch store.
- `internal/gates` holds the mechanical checks that run as tests and as `make` targets: the secret and content scans, the `.dockerignore` lint, the source rules for the ChatGPT route (credential handling, transport, import boundaries), the documentation checks that tie this README and `docs/` to the code, and the CI wiring check. Read the comment at the top of each gate file for what it can and cannot see.
- The GitHub Actions workflow in `.github/workflows/ci.yml` runs the secret and content scans, `go mod verify`, the build, `make check`, the Docker build-context check and `make supply-chain`. Every action is pinned to a commit.
- Run `make secret-scan` and `make check` before you commit.

## License

PromptEd Gateway is licensed under the GNU Affero General Public License, version 3 only (AGPL-3.0-only). The full text is in the [LICENSE](LICENSE) file. See [NOTICE](NOTICE) for the copyright line.

## Support

For a security problem, do not open an issue. Follow [SECURITY.md](SECURITY.md).

For bugs, questions or documentation gaps, open an issue in this repository. Include:
- The exact command or code that failed
- Environment info (OS, Go version, gateway version)
- Relevant logs, with credential values redacted
- Whether the issue reproduces consistently
