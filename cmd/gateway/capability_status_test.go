package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/prompted-labs/prompted-gateway/internal/auth"
	"github.com/prompted-labs/prompted-gateway/internal/upstream"
	"github.com/prompted-labs/prompted-gateway/internal/upstream/ollama"
)

// Capability statuses for Ollama: each capability item's status matches what the
// gateway does, one check per item, through the real handler chain and the real
// adapter over a stub daemon. The table below names the status each item is expected to carry; the
// adapter's CapabilitySet must agree, so a status change without a behaviour
// change (or the reverse) fails here.

// capDaemon is a stub Ollama daemon that answers the overlay reads and records
// every inference body and header set.
type capDaemon struct {
	srv   *httptest.Server
	mu    sync.Mutex
	tags  string
	ps    string
	infer http.HandlerFunc
	calls atomic.Int64
	reads atomic.Int64 // GET /api/tags and /api/ps
	last  []byte
	hdrs  []http.Header
}

const (
	capStream = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"stub-model\",\"content\":[],\"usage\":{\"input_tokens\":5,\"output_tokens\":0}}}\n\n"
)

func sseEv(name, data string) string { return "event: " + name + "\ndata: " + data + "\n\n" }

func capText(text string) string {
	return sseEv("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`) +
		sseEv("content_block_delta", fmt.Sprintf(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":%q}}`, text)) +
		sseEv("content_block_stop", `{"type":"content_block_stop","index":0}`)
}

func capEnd(stop string) string {
	return sseEv("message_delta", fmt.Sprintf(`{"type":"message_delta","delta":{"stop_reason":%q},"usage":{"input_tokens":5,"output_tokens":3}}`, stop)) +
		sseEv("message_stop", `{"type":"message_stop"}`)
}

func capReply(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, body)
	}
}

func capTags(entries ...string) string { return `{"models":[` + strings.Join(entries, ",") + `]}` }

func capEntry(name string, caps ...string) string {
	cs := make([]string, len(caps))
	for i, c := range caps {
		cs[i] = fmt.Sprintf("%q", c)
	}
	return fmt.Sprintf(`{"name":%q,"capabilities":[%s]}`, name, strings.Join(cs, ","))
}

func newCapDaemon(t *testing.T) *capDaemon {
	t.Helper()
	d := &capDaemon{ps: `{"models":[]}`}
	d.tags = capTags(
		capEntry("stub-model:latest", "completion", "tools", "thinking"),
		capEntry("stub-small:latest", "completion", "tools", "vision"),
		capEntry("nomic-embed-text:latest", "embedding"),
	)
	d.infer = capReply(capStream + capText("ok") + capEnd("end_turn"))
	d.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		d.mu.Lock()
		tags, ps, infer := d.tags, d.ps, d.infer
		d.mu.Unlock()
		switch {
		case r.URL.Path == "/api/tags":
			d.reads.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, tags)
			d.noteHeaders(r)
		case r.URL.Path == "/api/ps":
			d.reads.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, ps)
			d.noteHeaders(r)
		case r.URL.Path == "/v1/messages":
			d.calls.Add(1)
			d.mu.Lock()
			d.last = b
			d.mu.Unlock()
			d.noteHeaders(r)
			infer(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(func() { d.srv.CloseClientConnections(); d.srv.Close() })
	return d
}

func (d *capDaemon) noteHeaders(r *http.Request) {
	d.mu.Lock()
	d.hdrs = append(d.hdrs, r.Header.Clone())
	d.mu.Unlock()
}

func (d *capDaemon) body(t *testing.T) map[string]any {
	t.Helper()
	d.mu.Lock()
	b := d.last
	d.mu.Unlock()
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("the daemon saw no inference body: %v", err)
	}
	return m
}

func (d *capDaemon) rawBody() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return string(d.last)
}

type capHarness struct {
	t *testing.T
	d *capDaemon
	h http.Handler
}

func newCapHarness(t *testing.T, mod func(*capDaemon)) *capHarness {
	t.Helper()
	d := newCapDaemon(t)
	if mod != nil {
		mod(d)
	}
	return &capHarness{t: t, d: d, h: realChain(t, d.srv.URL)}
}

func (p *capHarness) do(method, path, body string) *httptest.ResponseRecorder {
	p.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("x-api-key", key32)
	req.Header.Set("content-type", "application/json")
	rec := httptest.NewRecorder()
	p.h.ServeHTTP(rec, req)
	return rec
}

// msg posts a non-streamed Messages request on the alias that maps to stub-model.
func (p *capHarness) msg(extra string) *httptest.ResponseRecorder {
	return p.msgOn("claude-sonnet-4-5", extra)
}

func (p *capHarness) msgOn(model, extra string) *httptest.ResponseRecorder {
	p.t.Helper()
	if extra == "" {
		extra = `"messages":[{"role":"user","content":"hello"}]`
	}
	return p.do(http.MethodPost, "/v1/messages", fmt.Sprintf(`{"model":%q,"max_tokens":64,%s}`, model, extra))
}

func (p *capHarness) streamed(extra string) *httptest.ResponseRecorder {
	p.t.Helper()
	return p.do(http.MethodPost, "/v1/messages", `{"model":"claude-sonnet-4-5","max_tokens":64,"stream":true,`+extra+`}`)
}

func (p *capHarness) wantRefused(rec *httptest.ResponseRecorder, calls int64, within string) {
	p.t.Helper()
	if rec.Code != http.StatusBadRequest {
		p.t.Fatalf("status = %d, want 400: %s", rec.Code, rec.Body.String())
	}
	if within != "" && !strings.Contains(rec.Body.String(), within) {
		p.t.Errorf("message does not say %q: %s", within, rec.Body.String())
	}
	if n := p.d.calls.Load(); n != calls {
		p.t.Errorf("the daemon served %d inference calls, want %d", n, calls)
	}
}

func (p *capHarness) respJSON(rec *httptest.ResponseRecorder) map[string]any {
	p.t.Helper()
	if rec.Code != http.StatusOK {
		p.t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		p.t.Fatal(err)
	}
	return m
}

const userMsg = `"messages":[{"role":"user","content":"hello"}]`

type capRow struct {
	status upstream.Status
	check  func(t *testing.T)
}

// TestOllamaCapabilityStatusesMatchBehaviour checks every capability item.
func TestOllamaCapabilityStatusesMatchBehaviour(t *testing.T) {
	rows := map[upstream.Item]capRow{
		upstream.ItemCountTokens: {upstream.StatusDegrade, func(t *testing.T) {
			p := newCapHarness(t, nil)
			rec := p.do(http.MethodPost, "/v1/messages/count_tokens", `{"model":"claude-sonnet-4-5",`+userMsg+`}`)
			m := p.respJSON(rec)
			if n, _ := m["input_tokens"].(float64); n <= 0 {
				t.Errorf("input_tokens = %v", m["input_tokens"])
			}
			if got := rec.Header().Get("x-prompted-gateway-token-count"); got != "estimate" {
				t.Errorf("token-count header = %q", got)
			}
			if p.d.calls.Load() != 0 {
				t.Error("count_tokens reached the daemon")
			}
		}},
		upstream.ItemForcedToolChoice: {upstream.StatusDegrade, func(t *testing.T) {
			p := newCapHarness(t, nil)
			p.respJSON(p.msg(`"tools":[{"name":"add","description":"d","input_schema":{"type":"object"}}],"tool_choice":{"type":"tool","name":"add"},` + userMsg))
			tc, _ := p.d.body(t)["tool_choice"].(map[string]any)
			if tc["type"] != "tool" || tc["name"] != "add" {
				t.Errorf("tool_choice = %v", tc)
			}
		}},
		upstream.ItemCacheControl: {upstream.StatusDegrade, func(t *testing.T) {
			p := newCapHarness(t, nil)
			p.respJSON(p.msg(`"system":[{"type":"text","text":"sys","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":[{"type":"text","text":"hi","cache_control":{"type":"ephemeral"}}]}]`))
			if strings.Contains(p.d.rawBody(), "cache_control") {
				t.Errorf("a cache marker reached the daemon: %s", p.d.rawBody())
			}
		}},
		upstream.ItemCitations: {upstream.StatusTypedError, func(t *testing.T) {
			p := newCapHarness(t, nil)
			p.wantRefused(p.msg(`"messages":[{"role":"user","content":[{"type":"document","source":{"type":"text","media_type":"text/plain","data":"x"},"citations":{"enabled":true}}]}]`), 0, "")
		}},
		upstream.ItemPDFDocument: {upstream.StatusTypedError, func(t *testing.T) {
			p := newCapHarness(t, nil)
			p.wantRefused(p.msg(`"messages":[{"role":"user","content":[{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"JVBERg=="}}]}]`), 0, "")
		}},
		upstream.ItemTextDocument: {upstream.StatusDegrade, func(t *testing.T) {
			p := newCapHarness(t, nil)
			p.respJSON(p.msg(`"messages":[{"role":"user","content":[{"type":"document","source":{"type":"text","media_type":"text/plain","data":"DOC-TEXT-MARKER"}}]}]`))
			raw := p.d.rawBody()
			if !strings.Contains(raw, "DOC-TEXT-MARKER") || strings.Contains(raw, `"type":"document"`) {
				t.Errorf("the document was not inlined as text: %s", raw)
			}
		}},
		upstream.ItemURLImages: {upstream.StatusTypedError, func(t *testing.T) {
			p := newCapHarness(t, nil)
			p.wantRefused(p.msgOn("claude-haiku-4-5", `"messages":[{"role":"user","content":[{"type":"image","source":{"type":"url","url":"https://example.invalid/x.png"}}]}]`), 0, "")
		}},
		upstream.ItemBase64Images: {upstream.StatusGenuine, func(t *testing.T) {
			p := newCapHarness(t, nil)
			img := `"messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo="}}]}]`
			p.respJSON(p.msgOn("claude-haiku-4-5", img)) // stub-small lists vision
			if !strings.Contains(p.d.rawBody(), "iVBORw0KGgo=") {
				t.Errorf("the image was not passed: %s", p.d.rawBody())
			}
			p.wantRefused(p.msg(img), 1, "does not accept images") // stub-model lists no vision
		}},
		upstream.ItemStreamedErrorEvents: {upstream.StatusDegrade, func(t *testing.T) {
			// The daemon ends the stream after the commit with no message_stop.
			p := newCapHarness(t, func(d *capDaemon) {
				d.infer = capReply(capStream + sseEv("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`) +
					sseEv("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"partial"}}`))
			})
			rec := p.streamed(userMsg)
			body := rec.Body.String()
			if !strings.Contains(body, "event: error") || strings.Contains(body, "event: message_stop") {
				t.Errorf("a cut stream must end in an error event and no message_stop:\n%s", body)
			}
		}},
		upstream.ItemThinkingSignature: {upstream.StatusDegrade, func(t *testing.T) {
			p := newCapHarness(t, func(d *capDaemon) {
				d.infer = capReply(capStream + capThink("reasoning") + capText("ok") + capEnd("end_turn"))
			})
			rec := p.streamed(`"thinking":{"type":"enabled","budget_tokens":1024},` + userMsg)
			body := rec.Body.String()
			if !strings.Contains(body, `"thinking_delta"`) || strings.Contains(body, "signature") || strings.Contains(body, "redacted_thinking") {
				t.Errorf("thinking must stream unsealed:\n%s", body)
			}
		}},
		upstream.ItemThinkingWhenOff: {upstream.StatusDegrade, func(t *testing.T) {
			p := newCapHarness(t, func(d *capDaemon) {
				d.infer = capReply(capStream + capThink("reasoning") + capText("ok") + capEnd("end_turn"))
			})
			rec := p.streamed(userMsg)
			if strings.Contains(rec.Body.String(), "thinking") || !strings.Contains(rec.Body.String(), `"text":"ok"`) {
				t.Errorf("unsolicited thinking reached the client:\n%s", rec.Body.String())
			}
		}},
		upstream.ItemBudgetTokens: {upstream.StatusDegrade, func(t *testing.T) {
			p := newCapHarness(t, nil)
			p.respJSON(p.msg(`"thinking":{"type":"enabled","budget_tokens":2048},` + userMsg))
			th, _ := p.d.body(t)["thinking"].(map[string]any)
			if n, _ := th["budget_tokens"].(float64); n != 2048 {
				t.Errorf("budget_tokens is forwarded as sent, got %v", th)
			}
		}},
		upstream.ItemToolJSONStreaming: {upstream.StatusDegrade, func(t *testing.T) {
			p := newCapHarness(t, func(d *capDaemon) {
				d.infer = capReply(capStream + capTool("call_abc123", "add", `{"a":1,"b":2}`) + capEnd("tool_use"))
			})
			m := p.respJSON(p.msg(`"tools":[{"name":"add","description":"d","input_schema":{"type":"object"}}],` + userMsg))
			blk := m["content"].([]any)[0].(map[string]any)
			in, _ := json.Marshal(blk["input"])
			if blk["type"] != "tool_use" || string(in) != `{"a":1,"b":2}` {
				t.Errorf("a single-delta tool call must assemble: %v", blk)
			}
		}},
		upstream.ItemToolIDs: {upstream.StatusDegrade, func(t *testing.T) {
			p := newCapHarness(t, func(d *capDaemon) {
				d.infer = capReply(capStream + capTool("call_abc123", "add", `{}`) + capEnd("tool_use"))
			})
			m := p.respJSON(p.msg(`"tools":[{"name":"add","description":"d","input_schema":{"type":"object"}}],` + userMsg))
			if id := m["content"].([]any)[0].(map[string]any)["id"]; id != "call_abc123" {
				t.Errorf("the daemon's tool id must pass verbatim, got %v", id)
			}
		}},
		upstream.ItemToolResultIsError: {upstream.StatusGenuine, func(t *testing.T) {
			p := newCapHarness(t, nil)
			p.respJSON(p.msg(`"messages":[{"role":"user","content":"go"},{"role":"assistant","content":[{"type":"tool_use","id":"call_1","name":"add","input":{}}]},` +
				`{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_1","is_error":true,"content":"boom"}]}],"tools":[{"name":"add","description":"d","input_schema":{"type":"object"}}]`))
			if !strings.Contains(p.d.rawBody(), `"is_error":true`) {
				t.Errorf("is_error was not passed: %s", p.d.rawBody())
			}
		}},
		upstream.ItemSampling: {upstream.StatusGenuine, func(t *testing.T) {
			p := newCapHarness(t, nil)
			p.respJSON(p.msg(`"temperature":0.2,"top_p":0.9,"top_k":40,` + userMsg))
			b := p.d.body(t)
			if b["temperature"] != 0.2 || b["top_p"] != 0.9 || b["top_k"] != float64(40) {
				t.Errorf("sampling not passed: %v", b)
			}
		}},
		upstream.ItemMaxTokens: {upstream.StatusGenuine, func(t *testing.T) {
			p := newCapHarness(t, nil)
			p.respJSON(p.do(http.MethodPost, "/v1/messages", `{"model":"claude-sonnet-4-5","max_tokens":77,`+userMsg+`}`))
			if p.d.body(t)["max_tokens"] != float64(77) {
				t.Errorf("max_tokens not passed: %v", p.d.body(t)["max_tokens"])
			}
		}},
		upstream.ItemStopSequences: {upstream.StatusDegrade, func(t *testing.T) {
			p := newCapHarness(t, func(d *capDaemon) { d.infer = capReply(capStream + capText("abcENDdef") + capEnd("end_turn")) })
			m := p.respJSON(p.msg(`"stop_sequences":["END"],` + userMsg))
			if ss, _ := p.d.body(t)["stop_sequences"].([]any); len(ss) != 1 || ss[0] != "END" {
				t.Errorf("stop_sequences not passed: %v", p.d.body(t)["stop_sequences"])
			}
			blk := m["content"].([]any)[0].(map[string]any)
			if blk["text"] != "abc" || m["stop_reason"] != "stop_sequence" || m["stop_sequence"] != "END" {
				t.Errorf("the gateway must enforce the sequence on a non-streamed response: %v", m)
			}
		}},
		upstream.ItemAssistantPrefill: {upstream.StatusDegrade, func(t *testing.T) {
			// Degrade: the trailing assistant turn is forwarded as the last message;
			// whether the model honours it is model-dependent (honoured by qwen3:4b,
			// ignored by gemma4:e2b, as measured against a live daemon).
			p := newCapHarness(t, nil)
			p.respJSON(p.msg(`"messages":[{"role":"user","content":"go"},{"role":"assistant","content":"PREFILL-MARKER"}]`))
			ms, _ := p.d.body(t)["messages"].([]any)
			last, _ := ms[len(ms)-1].(map[string]any)
			if last["role"] != "assistant" || !strings.Contains(p.d.rawBody(), "PREFILL-MARKER") {
				t.Errorf("the trailing assistant turn was not forwarded last: %v", ms)
			}
		}},
		upstream.ItemServerTools: {upstream.StatusTypedError, func(t *testing.T) {
			p := newCapHarness(t, nil)
			p.wantRefused(p.msg(`"tools":[{"type":"web_search_20250305","name":"web_search"}],`+userMsg), 0, "")
		}},
		upstream.ItemMetadataUserCM: {upstream.StatusDegrade, func(t *testing.T) {
			p := newCapHarness(t, nil)
			p.respJSON(p.msg(`"metadata":{"user_id":"u-123"},` + userMsg))
			md, _ := p.d.body(t)["metadata"].(map[string]any)
			if md["user_id"] != "u-123" {
				t.Errorf("metadata was not passed: %v", md)
			}
		}},
		upstream.ItemMessageBatches: {upstream.StatusGenuine, func(t *testing.T) {
			p := newCapHarness(t, nil)
			create := p.do(http.MethodPost, "/v1/messages/batches",
				`{"requests":[{"custom_id":"one","params":{"model":"claude-sonnet-4-5","max_tokens":16,`+userMsg+`}}]}`)
			b := p.respJSON(create)
			id, _ := b["id"].(string)
			if id == "" {
				t.Fatalf("no batch id: %v", b)
			}
			for { // wait on state, not on time
				got := p.respJSON(p.do(http.MethodGet, "/v1/messages/batches/"+id, ""))
				if got["processing_status"] == "ended" {
					break
				}
			}
			res := p.do(http.MethodGet, "/v1/messages/batches/"+id+"/results", "")
			if !strings.Contains(res.Body.String(), `"custom_id":"one"`) || !strings.Contains(res.Body.String(), `"succeeded"`) {
				t.Errorf("batch results: %s", res.Body.String())
			}
			if p.d.calls.Load() != 1 {
				t.Errorf("one batch item must cost one inference call, got %d", p.d.calls.Load())
			}
		}},
		upstream.ItemUpstreamUnavailable: {upstream.StatusTypedError, func(t *testing.T) {
			p := newCapHarness(t, func(d *capDaemon) {
				d.infer = func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusServiceUnavailable)
					_, _ = io.WriteString(w, "SECRET-DAEMON-TEXT")
				}
			})
			rec := p.msg("")
			if rec.Code < 500 || strings.Contains(rec.Body.String(), "SECRET-DAEMON-TEXT") || !strings.Contains(rec.Body.String(), `"type":"error"`) {
				t.Errorf("a daemon failure must be a typed error with fixed text: %d %s", rec.Code, rec.Body.String())
			}
		}},
		upstream.ItemContextOverflow: {upstream.StatusDegrade, func(t *testing.T) {
			p := newCapHarness(t, func(d *capDaemon) {
				d.ps = `{"models":[{"name":"stub-model:latest","model":"stub-model:latest","context_length":50}]}`
			})
			long := strings.Repeat("overflow filler words ", 100)
			p.wantRefused(p.msg(`"messages":[{"role":"user","content":"`+long+`"}]`), 0, "capability_rejected: prompt_too_long")
		}},
		upstream.ItemNonChatModel: {upstream.StatusTypedError, func(t *testing.T) {
			p := newCapHarness(t, func(d *capDaemon) {
				d.tags = capTags(capEntry("stub-model:latest", "completion"), capEntry("nomic-embed-text:latest", "embedding"))
			})
			p.wantRefused(p.msgOn("ollama/nomic-embed-text", ""), 0, "does not support chat")
			p.wantRefused(p.msg(`"tools":[{"name":"add","description":"d","input_schema":{"type":"object"}}],`+userMsg), 0, "does not support tools")
		}},
		upstream.ItemCredentialExpired: {upstream.StatusGenuine, func(t *testing.T) {
			// Not applicable: no credential is ever sent to the daemon, on any call.
			p := newCapHarness(t, nil)
			req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"claude-sonnet-4-5","max_tokens":8,`+userMsg+`}`))
			req.Header.Set("Authorization", "Bearer "+key32)
			rec := httptest.NewRecorder()
			p.h.ServeHTTP(rec, req)
			p.respJSON(rec)
			p.d.mu.Lock()
			defer p.d.mu.Unlock()
			if len(p.d.hdrs) == 0 {
				t.Fatal("the daemon saw no calls")
			}
			for _, h := range p.d.hdrs {
				if h.Get("Authorization") != "" || h.Get("X-Api-Key") != "" {
					t.Errorf("a credential header reached the daemon: %v", h)
				}
			}
		}},
		upstream.ItemPlanLimit: {upstream.StatusGenuine, func(t *testing.T) {
			// Not applicable: a daemon 429 is the ordinary closed-table 4xx
			// rejection, with no plan, account or retry wording.
			p := newCapHarness(t, func(d *capDaemon) {
				d.infer = func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTooManyRequests) }
			})
			rec := p.msg("")
			low := strings.ToLower(rec.Body.String())
			if rec.Code != http.StatusBadRequest || !strings.Contains(low, "ollama rejected the request") ||
				strings.Contains(low, "plan") || strings.Contains(low, "account") || rec.Header().Get("retry-after") != "" {
				t.Errorf("daemon 429: %d %s", rec.Code, rec.Body.String())
			}
		}},
	}

	// The adapter's CapabilitySet must agree with the table, item for item.
	ad, err := ollama.New(ollama.Config{BaseURL: mustBase(t, "http://127.0.0.1:11434"), Version: "test"})
	if err != nil {
		t.Fatal(err)
	}
	caps := ad.Capabilities("stub-model")
	for _, it := range upstream.Items() {
		row, ok := rows[it]
		if !ok {
			t.Errorf("capability item %q has no behaviour check", it)
			continue
		}
		if got := caps.Items[it].Status; got != row.status {
			t.Errorf("capability item %q: the adapter says %s, the behaviour check is written for %s", it, got, row.status)
		}
		t.Run(string(it), row.check)
	}
	if len(rows) != len(upstream.Items()) {
		t.Errorf("%d checks for %d capability items", len(rows), len(upstream.Items()))
	}
	_ = auth.EnvAPIKeys
}

func mustBase(t *testing.T, raw string) ollama.BaseURL {
	t.Helper()
	b, err := ollama.ParseBaseURL(raw)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func capThink(text string) string {
	return sseEv("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`) +
		sseEv("content_block_delta", fmt.Sprintf(`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":%q}}`, text)) +
		sseEv("content_block_stop", `{"type":"content_block_stop","index":0}`)
}

func capTool(id, name, args string) string {
	return sseEv("content_block_start", fmt.Sprintf(`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":%q,"name":%q,"input":{}}}`, id, name)) +
		sseEv("content_block_delta", fmt.Sprintf(`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":%q}}`, args)) +
		sseEv("content_block_stop", `{"type":"content_block_stop","index":0}`)
}
