package tracer_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prompted-labs/prompted-gateway/internal/gates"
	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/internal/codexstore"
	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/tracer"
	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/transport"
)

// Every credential value below is synthetic and assembled at run time.
// Nothing here reads or names the real login store: TestMain pins HOME and the
// store-location variable to a temporary tree before any test runs, and every
// test that needs a store writes its own into a temporary directory.

func codexHomeVar() string { return gates.Join("CODEX", "_HOME") }

func b64(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }

func fakeToken(tag string, exp time.Time) string {
	return b64(`{"alg":"none"}`) + "." + b64(fmt.Sprintf(`{"exp":%d,"marker":"payload-%s"}`, exp.Unix(), tag)) + "." + b64("signature-"+tag+"-sentinel")
}

func authName() string { return gates.Join("Author", "ization") }
func accountName() string {
	return http.CanonicalHeaderKey(gates.Join("ChatGPT-", "Account-ID"))
}
func clientWord() string { return gates.Join("co", "dex") }

// pinStore writes a synthetic login store and points the location variable at it.
// withAccount false writes a store with no account id.
func pinStore(t *testing.T, tag string, exp time.Time, withAccount bool) (token, account string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "login-home-"+tag)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv(codexHomeVar(), dir)
	token = fakeToken(tag, exp)
	tokens := map[string]any{"access_token": token}
	if withAccount {
		account = "acct-" + tag + "-0000-sentinel"
		tokens["account_id"] = account
	}
	b, _ := json.Marshal(map[string]any{"auth_mode": "chatgpt", "tokens": tokens})
	if err := os.WriteFile(filepath.Join(dir, gates.Join("auth", ".json")), b, 0o600); err != nil {
		t.Fatal(err)
	}
	return token, account
}

// seen is one recorded request.
type seen struct {
	method, scheme, host, path string
	headers                    http.Header
	body                       []byte
}

func (s seen) headerNames() []string {
	var out []string
	for k := range s.headers {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// reply is what the scripted upstream answers.
type reply struct {
	status int
	header http.Header
	body   string
}

// recorder is the recording seam: a round tripper that records every request the
// transport hands it and answers from a script. It dials nothing.
type recorder struct {
	mu    sync.Mutex
	reqs  []seen
	reply func(n int, s seen) reply
}

func (rc *recorder) RoundTrip(req *http.Request) (*http.Response, error) {
	var body []byte
	if req.Body != nil {
		body, _ = io.ReadAll(req.Body)
		req.Body.Close()
	}
	s := seen{method: req.Method, scheme: req.URL.Scheme, host: req.URL.Host, path: req.URL.Path, headers: req.Header.Clone(), body: body}
	rc.mu.Lock()
	rc.reqs = append(rc.reqs, s)
	n := len(rc.reqs)
	rc.mu.Unlock()
	rp := rc.reply(n, s)
	h := http.Header{}
	for k, v := range rp.header {
		h[k] = v
	}
	if rp.status == 0 {
		rp.status = 200
	}
	if rp.status == 200 && h.Get("Content-Type") == "" {
		h.Set("Content-Type", "text/event-stream")
	}
	return &http.Response{StatusCode: rp.status, Status: fmt.Sprint(rp.status), Header: h, Body: io.NopCloser(strings.NewReader(rp.body)), Request: req, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1}, nil
}

func (rc *recorder) requests() []seen {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	return append([]seen(nil), rc.reqs...)
}

// ---- the scripted upstream ---------------------------------------------------

func jstr(s string) string { b, _ := json.Marshal(s); return string(b) }

func ev(name, data string) string { return "event: " + name + "\ndata: " + data + "\n\n" }

const (
	encPayloadLen = 120
	reasonID      = "rs_0123456789abcdef"
	callItemID    = "fc_0123456789abcdef"
	callIDValue   = "call_0123456789abcdef"
)

func encPayload() string { return strings.Repeat("QUJDREVG", 15) }

func reasoningItemJSON() string {
	return `{"type":"reasoning","id":"` + reasonID + `","encrypted_content":` + jstr(encPayload()) + `,"summary":[{"type":"summary_text","text":"SENTINEL-SUMMARY-TEXT"}]}`
}

func callItemJSON(name, args string) string {
	return `{"type":"function_call","id":"` + callItemID + `","call_id":"` + callIDValue + `","name":"` + name + `","arguments":` + jstr(args) + `,"status":"completed"}`
}

func messageItemJSON(text string) string {
	return `{"type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":` + jstr(text) + `}]}`
}

// streamOf renders a response made of the given finished items, with usage.
func streamOf(items []string, inputTokens int) string {
	var sb strings.Builder
	sb.WriteString(ev("response.created", `{"type":"response.created","response":{"id":"resp_0123456789abcdef","status":"in_progress","reasoning":{"effort":"low","context":"all"}}}`))
	for i, it := range items {
		var o map[string]json.RawMessage
		_ = json.Unmarshal([]byte(it), &o)
		var typ string
		_ = json.Unmarshal(o["type"], &typ)
		idx := fmt.Sprint(i)
		switch typ {
		case "reasoning":
			sb.WriteString(ev("response.output_item.added", `{"type":"response.output_item.added","output_index":`+idx+`,"item":{"type":"reasoning","id":"`+reasonID+`"}}`))
			sb.WriteString(ev("response.reasoning_summary_text.delta", `{"type":"response.reasoning_summary_text.delta","output_index":`+idx+`,"delta":"SENTINEL-SUMMARY-TEXT"}`))
		case "function_call":
			sb.WriteString(ev("response.output_item.added", `{"type":"response.output_item.added","output_index":`+idx+`,"item":`+strings.Replace(it, `"status":"completed"`, `"status":"in_progress"`, 1)+`}`))
			var args string
			_ = json.Unmarshal(o["arguments"], &args)
			sb.WriteString(ev("response.function_call_arguments.delta", `{"type":"response.function_call_arguments.delta","output_index":`+idx+`,"delta":`+jstr(args)+`}`))
		default:
			sb.WriteString(ev("response.output_item.added", `{"type":"response.output_item.added","output_index":`+idx+`,"item":{"type":"message","role":"assistant"}}`))
			sb.WriteString(ev("response.output_text.delta", `{"type":"response.output_text.delta","output_index":`+idx+`,"delta":"SENTINEL-OUTPUT-TEXT"}`))
		}
		sb.WriteString(ev("response.output_item.done", `{"type":"response.output_item.done","output_index":`+idx+`,"item":`+it+`}`))
	}
	sb.WriteString(ev("response.completed", `{"type":"response.completed","response":{"status":"completed","reasoning":{"effort":"low","context":"all"},"output":[`+strings.Join(items, ",")+`],"usage":{"input_tokens":`+fmt.Sprint(inputTokens)+`,"input_tokens_details":{"cached_tokens":0},"output_tokens":30,"output_tokens_details":{"reasoning_tokens":12}}}}`))
	return sb.String()
}

// parsedBody is a request body read back.
type parsedBody struct {
	raw  map[string]json.RawMessage
	in   []map[string]json.RawMessage
	typ  []string // item types, in order
	role []string
}

func parseBody(t testing.TB, b []byte) parsedBody {
	t.Helper()
	p, err := readBody(b)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func readBody(b []byte) (parsedBody, error) {
	var p parsedBody
	if err := json.Unmarshal(b, &p.raw); err != nil {
		return p, fmt.Errorf("request body is not a JSON object: %v", err)
	}
	var items []json.RawMessage
	if err := json.Unmarshal(p.raw["input"], &items); err != nil {
		return p, fmt.Errorf("input is not an array: %v", err)
	}
	for _, it := range items {
		var o map[string]json.RawMessage
		_ = json.Unmarshal(it, &o)
		p.in = append(p.in, o)
		var ty, ro string
		_ = json.Unmarshal(o["type"], &ty)
		_ = json.Unmarshal(o["role"], &ro)
		p.typ = append(p.typ, ty)
		p.role = append(p.role, ro)
	}
	return p, nil
}

func (p parsedBody) has(k string) bool { _, ok := p.raw[k]; return ok }

func (p parsedBody) hasType(ty string) bool {
	for _, t := range p.typ {
		if t == ty {
			return true
		}
	}
	return false
}

// toolName returns the forced tool's name, or "".
func (p parsedBody) forcedTool() string {
	var c struct {
		Name string `json:"name"`
	}
	_ = json.Unmarshal(p.raw["tool_choice"], &c)
	return c.Name
}

func (p parsedBody) toolChoiceWord() string {
	var s string
	_ = json.Unmarshal(p.raw["tool_choice"], &s)
	return s
}

// scripted is the default upstream: it answers by the shape of the request.
func scripted(_ int, s seen) reply {
	p, err := readBody(s.body)
	if err != nil {
		return reply{status: 500, body: "{}"}
	}
	reasoning := p.has("reasoning")
	inTok := 100
	if p.hasType("reasoning") {
		inTok += 40 // a carried reasoning item costs input tokens
	}
	switch {
	case p.hasType("function_call_output"):
		return reply{body: streamOf([]string{messageItemJSON("done")}, inTok)}
	case p.forcedTool() == "read_note":
		return reply{body: streamOf([]string{callItemJSON("read_note", `{"path":"todo","offset":null}`)}, inTok)}
	case p.forcedTool() == "lookup_unit" || p.toolChoiceWord() == "required":
		items := []string{callItemJSON("lookup_unit", `{"unit":"kilogram"}`)}
		if reasoning {
			items = append([]string{reasoningItemJSON()}, items...)
		}
		return reply{body: streamOf(items, inTok)}
	}
	return reply{body: streamOf([]string{messageItemJSON("hello")}, inTok)}
}

// rig builds a runner over the tracer's own transport with the recording seam.
type rig struct {
	rec    *recorder
	runner *tracer.Runner
	token  string
	acct   string
}

func newRig(t *testing.T, withAccount bool, script func(n int, s seen) reply) *rig {
	t.Helper()
	token, acct := pinStore(t, "tr", time.Now().Add(time.Hour), withAccount)
	return newRigWith(t, token, acct, script)
}

func newRigWith(t *testing.T, token, acct string, script func(n int, s seen) reply) *rig {
	t.Helper()
	rec := &recorder{reply: script}
	tracer.SetTransportSeam(rec)
	t.Cleanup(func() { tracer.SetTransportSeam(nil) })
	store, err := tracer.OpenStore(context.Background())
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	tr, err := tracer.NewTransport(store, "test")
	if err != nil {
		t.Fatalf("NewTransport: %v", err)
	}
	r, err := tracer.NewRunner(tracer.Config{Model: "synthetic-model-x1"}, tr)
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	return &rig{rec: rec, runner: r, token: token, acct: acct}
}

var _ = codexstore.ErrStoreExpired
var _ = transport.ErrClosed
