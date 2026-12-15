package chatgpt_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/prompted-labs/prompted-gateway/internal/upstream"
)

// Capability rows for ChatGPT: each row's status matches what the gateway does, one
// check per row, through the real handler chain and the real adapter over a
// recording round tripper that serves the committed (minimized) fixtures or a
// scripted reply. The table below names the status each row must carry; the
// adapter's CapabilitySet must agree, so a status change without a behaviour
// change (or the reverse) fails here. Nothing dials.

var wantStatus = map[upstream.Item]upstream.Status{
	upstream.ItemCountTokens:         upstream.StatusDegrade,
	upstream.ItemForcedToolChoice:    upstream.StatusGenuine,
	upstream.ItemCacheControl:        upstream.StatusDegrade,
	upstream.ItemCitations:           upstream.StatusTypedError,
	upstream.ItemPDFDocument:         upstream.StatusTypedError,
	upstream.ItemTextDocument:        upstream.StatusDegrade,
	upstream.ItemURLImages:           upstream.StatusTypedError,
	upstream.ItemBase64Images:        upstream.StatusGenuine,
	upstream.ItemStreamedErrorEvents: upstream.StatusGenuine,
	upstream.ItemThinkingSignature:   upstream.StatusDegrade,
	upstream.ItemThinkingWhenOff:     upstream.StatusGenuine,
	upstream.ItemBudgetTokens:        upstream.StatusDegrade,
	upstream.ItemToolJSONStreaming:   upstream.StatusGenuine,
	upstream.ItemToolIDs:             upstream.StatusDegrade,
	upstream.ItemToolResultIsError:   upstream.StatusDegrade,
	upstream.ItemSampling:            upstream.StatusDegrade,
	upstream.ItemMaxTokens:           upstream.StatusDegrade,
	upstream.ItemStopSequences:       upstream.StatusDegrade,
	upstream.ItemAssistantPrefill:    upstream.StatusDegrade,
	upstream.ItemServerTools:         upstream.StatusTypedError,
	upstream.ItemMetadataUserCM:      upstream.StatusDegrade,
	upstream.ItemMessageBatches:      upstream.StatusGenuine,
	upstream.ItemUpstreamUnavailable: upstream.StatusTypedError,
	upstream.ItemContextOverflow:     upstream.StatusTypedError,
	upstream.ItemNonChatModel:        upstream.StatusGenuine,
	upstream.ItemCredentialExpired:   upstream.StatusTypedError,
	upstream.ItemPlanLimit:           upstream.StatusTypedError,
}

// fixtureReply serves a committed fixture as a 200 event stream.
func fixtureReply(name string) func(*http.Request) (*http.Response, error) {
	return func(r *http.Request) (*http.Response, error) { return fixtureResponse(r, name), nil }
}

// statusReply answers a scripted status with a small JSON error body and the
// given extra headers.
func statusReply(status int, body string, hdr map[string]string) func(*http.Request) (*http.Response, error) {
	return func(r *http.Request) (*http.Response, error) {
		h := http.Header{"Content-Type": {"application/json"}}
		for k, v := range hdr {
			h.Set(k, v)
		}
		return &http.Response{StatusCode: status, Header: h, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	}
}

// postJSON posts body to path on the chain with the gateway key.
func (c *chain) postJSON(path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("x-api-key", gatewayKey)
	req.Header.Set("anthropic-version", "2023-06-01")
	rec := httptest.NewRecorder()
	c.h.ServeHTTP(rec, req)
	return rec
}

// msg builds a /v1/messages body for the ChatGPT alias; extra is spliced in as
// additional top-level members (starting with a comma) and messages replaces the
// default single user turn when not empty.
func msg(extra, messages string) string {
	if messages == "" {
		messages = `[{"role":"user","content":"hello"}]`
	}
	return `{"model":"claude-gpt","max_tokens":64,"messages":` + messages + extra + `}`
}

// hostBody is the body of the last request the stand-in host received.
func (c *chain) hostBody(t *testing.T) string {
	t.Helper()
	rs := c.chat.requests()
	if len(rs) == 0 {
		t.Fatal("the host received no request")
	}
	return rs[len(rs)-1].body
}

func (c *chain) hostJSON(t *testing.T) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(c.hostBody(t)), &m); err != nil {
		t.Fatalf("host body is not JSON: %v", err)
	}
	return m
}

const toolDef = `"tools":[{"name":"read_file","description":"d","input_schema":{"type":"object","properties":{"path":{"type":"string"}}}}]`

// TestCapabilityRowsMatchBehaviour checks each capability row against the
// behaviour of the real handler chain.
func TestCapabilityRowsMatchBehaviour(t *testing.T) {
	useStore(t, fakeToken("caprows", time.Now().Add(2*time.Hour)), "")
	probe := map[upstream.Item]func(t *testing.T, ch *chain){}

	probe[upstream.ItemCountTokens] = func(t *testing.T, ch *chain) {
		before := len(ch.chat.requests())
		rec := ch.postJSON("/v1/messages/count_tokens", msg("", ""))
		if rec.Code != http.StatusOK || rec.Header().Get("x-prompted-gateway-token-count") != "estimate" {
			t.Fatalf("count_tokens: %d %v", rec.Code, rec.Header())
		}
		if len(ch.chat.requests()) != before {
			t.Error("count_tokens made an upstream request")
		}
	}
	probe[upstream.ItemForcedToolChoice] = func(t *testing.T, ch *chain) {
		ch.chat.reply = fixtureReply("tool_call_required.sse")
		rec := ch.postJSON("/v1/messages", msg(`,`+toolDef+`,"tool_choice":{"type":"any"}`, ""))
		if rec.Code != http.StatusOK {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
		if got := ch.hostJSON(t)["tool_choice"]; got != "required" {
			t.Errorf("tool_choice = %v", got)
		}
		rec = ch.postJSON("/v1/messages", msg(`,`+toolDef+`,"tool_choice":{"type":"tool","name":"read_file"}`, ""))
		tc, _ := ch.hostJSON(t)["tool_choice"].(map[string]any)
		if rec.Code != http.StatusOK || tc["type"] != "function" || tc["name"] != "read_file" {
			t.Errorf("named tool_choice = %v", tc)
		}
	}
	probe[upstream.ItemCacheControl] = func(t *testing.T, ch *chain) {
		rec := ch.postJSON("/v1/messages", msg("", `[{"role":"user","content":[{"type":"text","text":"hello","cache_control":{"type":"ephemeral"}}]}]`))
		if rec.Code != http.StatusOK || strings.Contains(ch.hostBody(t), "cache_control") {
			t.Errorf("cache_control: %d, forwarded=%v", rec.Code, strings.Contains(ch.hostBody(t), "cache_control"))
		}
	}
	refused := func(item upstream.Item, content string) {
		probe[item] = func(t *testing.T, ch *chain) {
			before := len(ch.chat.requests())
			rec := ch.postJSON("/v1/messages", msg("", `[{"role":"user","content":`+content+`}]`))
			if rec.Code < 400 || rec.Code >= 500 || !strings.Contains(rec.Body.String(), `"type":"invalid_request_error"`) {
				t.Errorf("not refused as a client error: %d %s", rec.Code, rec.Body)
			}
			if len(ch.chat.requests()) != before {
				t.Error("a refused request reached the host")
			}
		}
	}
	refused(upstream.ItemCitations, `[{"type":"document","source":{"type":"text","media_type":"text/plain","data":"x"},"citations":{"enabled":true}}]`)
	refused(upstream.ItemPDFDocument, `[{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"AAAA"}}]`)
	refused(upstream.ItemURLImages, `[{"type":"image","source":{"type":"url","url":"https://example.invalid/a.png"}}]`)
	probe[upstream.ItemTextDocument] = func(t *testing.T, ch *chain) {
		rec := ch.postJSON("/v1/messages", msg("", `[{"role":"user","content":[{"type":"document","source":{"type":"text","media_type":"text/plain","data":"doc-body-text"}}]}]`))
		if rec.Code != http.StatusOK || !strings.Contains(ch.hostBody(t), "doc-body-text") || strings.Contains(ch.hostBody(t), `"document"`) {
			t.Errorf("text document: %d %s", rec.Code, ch.hostBody(t))
		}
	}
	probe[upstream.ItemBase64Images] = func(t *testing.T, ch *chain) {
		rec := ch.postJSON("/v1/messages", msg("", `[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}}]}]`))
		if rec.Code != http.StatusOK || !strings.Contains(ch.hostBody(t), `"input_image"`) || !strings.Contains(ch.hostBody(t), "data:image/png;base64,AAAA") {
			t.Errorf("base64 image: %d %s", rec.Code, ch.hostBody(t))
		}
	}
	probe[upstream.ItemStreamedErrorEvents] = func(t *testing.T, ch *chain) {
		ch.chat.reply = func(r *http.Request) (*http.Response, error) {
			body := "event: response.created\ndata: {\"response\":{\"id\":\"synth-resp-1\"}}\n\n" +
				"event: response.output_item.added\ndata: {\"item\":{\"id\":\"synth-item-1\",\"role\":\"assistant\",\"type\":\"message\",\"content\":[]},\"output_index\":0}\n\n" +
				"event: response.output_text.delta\ndata: {\"item_id\":\"synth-item-1\",\"delta\":\"synth-word-1\",\"output_index\":0,\"content_index\":0}\n\n" +
				"event: error\ndata: {\"type\":\"error\",\"code\":\"server_error\"}\n\n"
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
		}
		rec := ch.postJSON("/v1/messages", msg(`,"stream":true`, ""))
		if !strings.Contains(rec.Body.String(), "event: error") || strings.Contains(rec.Body.String(), "message_stop") {
			t.Errorf("streamed failure: %s", rec.Body)
		}
	}
	probe[upstream.ItemThinkingSignature] = func(t *testing.T, ch *chain) {
		ch.chat.reply = fixtureReply("reasoning_message_turn.sse")
		rec := ch.postJSON("/v1/messages", msg(`,"thinking":{"type":"enabled","budget_tokens":2048}`, ""))
		var resp struct {
			Content []struct {
				Type      string `json:"type"`
				Signature string `json:"signature"`
				Data      string `json:"data"`
			} `json:"content"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &resp)
		// The fixture's reasoning item has no summary text, so the sealed material
		// rides a redacted_thinking block; a summary would ride a thinking block's
		// signature. Both carry the same sealed value.
		sig, kind := "", ""
		for _, b := range resp.Content {
			switch b.Type {
			case "thinking":
				sig, kind = b.Signature, b.Type
			case "redacted_thinking":
				sig, kind = b.Data, b.Type
			}
		}
		if !strings.HasPrefix(sig, "pgw1.chatgpt.") {
			t.Fatalf("the thinking signature is not sealed: %s", rec.Body)
		}
		// Degrade: replaying it is off, so the next request carries no reasoning item.
		block := `{"type":"redacted_thinking","data":"` + sig + `"}`
		if kind == "thinking" {
			block = `{"type":"thinking","thinking":"","signature":"` + sig + `"}`
		}
		hist := `[{"role":"user","content":"hello"},` + `{"role":"assistant","content":[` + block + `,{"type":"text","text":"x"}]},{"role":"user","content":"more"}]`
		ch.postJSON("/v1/messages", msg(`,"thinking":{"type":"enabled","budget_tokens":2048}`, hist))
		if strings.Contains(ch.hostBody(t), `"type":"reasoning"`) || strings.Contains(ch.hostBody(t), "pgw1.") {
			t.Error("a reasoning item was replayed with replay off")
		}
	}
	probe[upstream.ItemThinkingWhenOff] = func(t *testing.T, ch *chain) {
		ch.chat.reply = fixtureReply("reasoning_message_turn.sse")
		rec := ch.postJSON("/v1/messages", msg("", ""))
		if strings.Contains(rec.Body.String(), `"type":"thinking"`) || strings.Contains(ch.hostBody(t), `"reasoning":`) {
			t.Errorf("thinking leaked while off: request %s", ch.hostBody(t))
		}
	}
	probe[upstream.ItemBudgetTokens] = func(t *testing.T, ch *chain) {
		ch.chat.reply = fixtureReply("reasoning_message_turn.sse")
		ch.postJSON("/v1/messages", msg(`,"thinking":{"type":"enabled","budget_tokens":1234}`, ""))
		r, _ := ch.hostJSON(t)["reasoning"].(map[string]any)
		if e, _ := r["effort"].(string); e == "" || strings.Contains(ch.hostBody(t), "1234") {
			t.Errorf("budget not mapped to an effort band: %v", r)
		}
	}
	probe[upstream.ItemToolJSONStreaming] = func(t *testing.T, ch *chain) {
		ch.chat.reply = fixtureReply("tool_call_turn.sse")
		rec := ch.postJSON("/v1/messages", msg(`,`+toolDef+`,"stream":true`, ""))
		if n := strings.Count(rec.Body.String(), "input_json_delta"); n < 2 {
			t.Errorf("tool arguments arrived in %d deltas, want the upstream's fragments", n)
		}
	}
	probe[upstream.ItemToolIDs] = func(t *testing.T, ch *chain) {
		ch.chat.reply = fixtureReply("tool_call_turn.sse")
		rec := ch.postJSON("/v1/messages", msg(`,`+toolDef, ""))
		var resp struct {
			Content []struct {
				Type string `json:"type"`
				ID   string `json:"id"`
			} `json:"content"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &resp)
		id := ""
		for _, b := range resp.Content {
			if b.Type == "tool_use" {
				id = b.ID
			}
		}
		if id != "synth-call-1" {
			t.Fatalf("tool_use id = %q, want the upstream call id verbatim: %s", id, rec.Body)
		}
		hist := `[{"role":"user","content":"go"},{"role":"assistant","content":[{"type":"tool_use","id":"` + id + `","name":"synth_tool-1","input":{"synth_key":"synth-value-1"}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"` + id + `","content":"done"}]}]`
		ch.chat.reply = fixtureReply("tool_round_trip_reply.sse")
		ch.postJSON("/v1/messages", msg(`,`+toolDef, hist))
		b := ch.hostBody(t)
		if !strings.Contains(b, `"call_id":"synth-call-1"`) || strings.Contains(b, `"id":"synth-call-1"`) {
			t.Errorf("history ids not carried as call_id only: %s", b)
		}
	}
	probe[upstream.ItemToolResultIsError] = func(t *testing.T, ch *chain) {
		hist := `[{"role":"user","content":"go"},{"role":"assistant","content":[{"type":"tool_use","id":"call_1","name":"read_file","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_1","is_error":true,"content":"boom-text"}]}]`
		rec := ch.postJSON("/v1/messages", msg(`,`+toolDef, hist))
		if rec.Code != http.StatusOK || !strings.Contains(ch.hostBody(t), "boom-text") || strings.Contains(ch.hostBody(t), "is_error") {
			t.Errorf("is_error: %d %s", rec.Code, ch.hostBody(t))
		}
	}
	probe[upstream.ItemSampling] = func(t *testing.T, ch *chain) {
		ch.postJSON("/v1/messages", msg(`,"temperature":0.2,"top_p":0.9,"top_k":5`, ""))
		b := ch.hostBody(t)
		for _, k := range []string{"temperature", "top_p", "top_k"} {
			if strings.Contains(b, k) {
				t.Errorf("%s was forwarded", k)
			}
		}
	}
	probe[upstream.ItemMaxTokens] = func(t *testing.T, ch *chain) {
		rec := ch.postJSON("/v1/messages", `{"model":"claude-gpt","max_tokens":1,"messages":[{"role":"user","content":"hello"}]}`)
		if strings.Contains(ch.hostBody(t), "max_") || !strings.Contains(rec.Body.String(), `"stop_reason":"max_tokens"`) {
			t.Errorf("max_tokens: request %s, response %s", ch.hostBody(t), rec.Body)
		}
	}
	probe[upstream.ItemStopSequences] = func(t *testing.T, ch *chain) {
		rec := ch.postJSON("/v1/messages", msg(`,"stop_sequences":["synth-word-2"]`, ""))
		if strings.Contains(ch.hostBody(t), "stop") && strings.Contains(ch.hostBody(t), "synth-word-2") {
			t.Error("stop sequences were forwarded")
		}
		if !strings.Contains(rec.Body.String(), `"stop_reason":"stop_sequence"`) {
			t.Errorf("non-streamed stop sequence not enforced: %s", rec.Body)
		}
		srec := ch.postJSON("/v1/messages", msg(`,"stream":true,"stop_sequences":["synth-word-2"]`, ""))
		if strings.Contains(srec.Body.String(), `"stop_reason":"stop_sequence"`) {
			t.Error("a streamed request was enforced; the note says it is not")
		}
	}
	probe[upstream.ItemAssistantPrefill] = func(t *testing.T, ch *chain) {
		rec := ch.postJSON("/v1/messages", msg("", `[{"role":"user","content":"hello"},{"role":"assistant","content":"The answer is"}]`))
		in, _ := ch.hostJSON(t)["input"].([]any)
		last, _ := in[len(in)-1].(map[string]any)
		if rec.Code != http.StatusOK || last["role"] != "assistant" {
			t.Errorf("prefill: %d last=%v", rec.Code, last)
		}
	}
	probe[upstream.ItemServerTools] = func(t *testing.T, ch *chain) {
		before := len(ch.chat.requests())
		rec := ch.postJSON("/v1/messages", msg(`,"mcp_servers":[{"type":"url","url":"https://example.invalid/mcp","name":"m"}]`, ""))
		if rec.Code != http.StatusBadRequest || len(ch.chat.requests()) != before {
			t.Errorf("server tools: %d, host requests +%d", rec.Code, len(ch.chat.requests())-before)
		}
	}
	probe[upstream.ItemMetadataUserCM] = func(t *testing.T, ch *chain) {
		rec := ch.postJSON("/v1/messages", msg(`,"metadata":{"user_id":"u-1"},"context_management":{"edits":[]},"service_tier":"auto"`, ""))
		b := ch.hostBody(t)
		if rec.Code != http.StatusOK || strings.Contains(b, "user_id") || strings.Contains(b, "context_management") || strings.Contains(b, "service_tier") {
			t.Errorf("metadata: %d %s", rec.Code, b)
		}
	}
	probe[upstream.ItemMessageBatches] = func(t *testing.T, ch *chain) {
		body := `{"requests":[{"custom_id":"g","params":` + msg("", "") + `}]}`
		rec := ch.postJSON("/v1/messages/batches", body)
		if rec.Code != http.StatusOK {
			t.Fatalf("batch create: %d %s", rec.Code, rec.Body)
		}
		var b struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &b)
		deadline := time.Now().Add(10 * time.Second)
		for {
			req := httptest.NewRequest(http.MethodGet, "/v1/messages/batches/"+b.ID+"/results", nil)
			req.Header.Set("x-api-key", gatewayKey)
			rr := httptest.NewRecorder()
			ch.h.ServeHTTP(rr, req)
			if rr.Code == http.StatusOK && strings.Contains(rr.Body.String(), `"type":"succeeded"`) {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("the batch item did not succeed: %d %s", rr.Code, rr.Body)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	probe[upstream.ItemUpstreamUnavailable] = func(t *testing.T, ch *chain) {
		ch.chat.reply = statusReply(503, `{"error":{"message":"SENTINEL-body"}}`, nil)
		rec := ch.postJSON("/v1/messages", msg("", ""))
		if rec.Code != http.StatusBadGateway || strings.Contains(rec.Body.String(), "SENTINEL") ||
			!strings.Contains(rec.Body.String(), upstream.NewError(upstream.MsgChatGPT5xx).Msg) {
			t.Errorf("503: %d %s", rec.Code, rec.Body)
		}
	}
	probe[upstream.ItemContextOverflow] = func(t *testing.T, ch *chain) {
		ch.chat.reply = statusReply(400, `{"error":{"code":"context_length_exceeded","type":"invalid_request_error"}}`, nil)
		rec := ch.postJSON("/v1/messages", msg("", ""))
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), upstream.NewError(upstream.MsgPromptTooLong).Msg) {
			t.Errorf("context overflow: %d %s", rec.Code, rec.Body)
		}
	}
	probe[upstream.ItemNonChatModel] = func(t *testing.T, ch *chain) {
		// Not applicable to this route: there is no preflight, so a model is never
		// refused for its kind before a call.
		if rec := ch.postJSON("/v1/messages", msg("", "")); rec.Code != http.StatusOK {
			t.Errorf("%d %s", rec.Code, rec.Body)
		}
	}
	probe[upstream.ItemPlanLimit] = func(t *testing.T, ch *chain) {
		ch.chat.reply = statusReply(429, `{"error":{"code":"usage_limit_reached","type":"usage_limit_reached"}}`, map[string]string{"Retry-After": "90"})
		rec := ch.postJSON("/v1/messages", msg("", ""))
		if rec.Code != http.StatusTooManyRequests || rec.Header().Get("retry-after") != "90" ||
			!strings.Contains(rec.Body.String(), `"type":"rate_limit_error"`) {
			t.Errorf("plan limit: %d %v %s", rec.Code, rec.Header(), rec.Body)
		}
	}

	ad := newChain(t).ad
	cs := ad.Capabilities("any")
	for _, it := range upstream.Items() {
		it := it
		t.Run(string(it), func(t *testing.T) {
			if got, want := cs.Get(it).Status, wantStatus[it]; got != want {
				t.Errorf("status = %v, want %v", got, want)
			}
			if cs.Get(it).Note == "" {
				t.Error("no disclosure note")
			}
			if it == upstream.ItemCredentialExpired {
				return // proved by TestA3_ExpiredStoreMakesNoRequest
			}
			p := probe[it]
			if p == nil {
				t.Fatal("no probe for this row")
			}
			p(t, newChain(t))
		})
	}
	if _, err := os.Stat(filepath.Join("testdata", "message_turn.sse")); err != nil {
		t.Fatal(err)
	}
}
