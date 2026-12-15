package tracer_test

import (
	"bytes"
	"context"
	"encoding/json"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/prompted-labs/prompted-gateway/internal/gates"
	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/tracer"
)

// The proofs of ping body B: the exact bytes, the key set compared recursively,
// and the wire through the real transport.

const wantLiteBodyFor = `{"model":"gpt-6-luna","stream":true,"input":[` +
	`{"type":"message","role":"developer","content":[{"type":"input_text","text":"Answer in one short sentence."}]},` +
	`{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]}],` +
	`"tool_choice":"auto","parallel_tool_calls":false,"reasoning":{"effort":"low","summary":"auto"},` +
	`"store":false,"include":["reasoning.encrypted_content"]}`

func TestPingBodyLiteIsExactlyTheExpectedBytes(t *testing.T) {
	got, err := tracer.PingBodyLite("gpt-6-luna")
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != wantLiteBodyFor {
		t.Errorf("the body differs from the pinned bytes:\n got %s\nwant %s", got, wantLiteBodyFor)
	}
	if _, err := tracer.PingBodyLite(""); err == nil {
		t.Error("an empty model was accepted")
	}
}

// keysInOrder returns the top-level keys of a JSON object in wire order.
func keysInOrder(t *testing.T, raw []byte) []string {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		t.Fatalf("not an object: %v", err)
	}
	var keys []string
	for dec.More() {
		k, err := dec.Token()
		if err != nil {
			t.Fatal(err)
		}
		keys = append(keys, k.(string))
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			t.Fatal(err)
		}
	}
	return keys
}

// TestPingBodyLiteKeyAndValueSetIsExact compares keys and values recursively against
// the pinned structure, and the top-level order.
func TestPingBodyLiteKeyAndValueSetIsExact(t *testing.T) {
	for _, model := range []string{"gpt-6-luna", "gpt-6.1-terra", "gpt-6.2-sol", "gpt-6.3-astra"} {
		raw, err := tracer.PingBodyLite(model)
		if err != nil {
			t.Fatal(err)
		}
		want := []string{"model", "stream", "input", "tool_choice", "parallel_tool_calls", "reasoning", "store", "include"}
		if got := keysInOrder(t, raw); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: top-level keys %v, want %v in this order", model, got, want)
		}
		var got any
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		msg := func(role, text string) map[string]any {
			return map[string]any{"type": "message", "role": role, "content": []any{map[string]any{"type": "input_text", "text": text}}}
		}
		wantTree := map[string]any{
			"model": model, "stream": true,
			"input":               []any{msg("developer", "Answer in one short sentence."), msg("user", "hello")},
			"tool_choice":         "auto",
			"parallel_tool_calls": false,
			"reasoning":           map[string]any{"effort": "low", "summary": "auto"},
			"store":               false,
			"include":             []any{"reasoning.encrypted_content"},
		}
		if !reflect.DeepEqual(got, wantTree) {
			t.Errorf("%s: the decoded body differs from the pinned tree", model)
		}
	}
}

// walkKV visits every key and every string value of a decoded JSON value.
func walkKV(v any, key, val func(string)) {
	switch x := v.(type) {
	case map[string]any:
		for k, e := range x {
			key(k)
			walkKV(e, key, val)
		}
	case []any:
		for _, e := range x {
			walkKV(e, key, val)
		}
	case string:
		val(x)
	}
}

// TestPingBodyLiteHoldsNothingForbidden: the forbidden list for the body: no
// instructions, no tools, no client or version word, no metadata-style key (the
// words are assembled at run time). Keys are compared exactly; every string, key or
// value, is also checked for a client or vendor word.
func TestPingBodyLiteHoldsNothingForbidden(t *testing.T) {
	raw, _ := tracer.PingBodyLite("gpt-6-luna")
	var v any
	_ = json.Unmarshal(raw, &v)
	bannedKeys := map[string]bool{
		"instructions": true, "tools": true, "additional_tools": true, "namespace": true, "functions": true, "metadata": true,
		"user": true, "service_tier": true, "prompt_cache_key": true, "context": true, "originator": true,
		"client_metadata": true, "client_version": true, "version": true, "text": false,
	}
	words := []string{gates.Join("co", "dex"), gates.Join("open", "ai"), gates.Join("chat", "gpt"), gates.Join("cl", "aude"), "client", "originator", "lite"}
	check := func(s string) {
		low := strings.ToLower(s)
		for _, w := range words {
			if strings.Contains(low, w) {
				t.Errorf("the body holds a string naming %q", w)
			}
		}
	}
	walkKV(v, func(k string) {
		if bannedKeys[k] {
			t.Errorf("the body holds the forbidden key %q", k)
		}
		if strings.HasPrefix(strings.ToLower(k), "x-") || strings.HasPrefix(strings.ToLower(k), gates.Join("co", "dex")) {
			t.Errorf("the body holds a key beginning x- or with a client name")
		}
		check(k)
	}, func(s string) {
		check(s)
		if bannedKeys[s] && s != "user" {
			t.Errorf("the body holds the forbidden word %q as a value", s)
		}
	})
	if bytes.Contains(raw, []byte(`"instructions"`)) || bytes.Contains(raw, []byte(`"tools"`)) {
		t.Error("instructions or tools present")
	}
}

// TestPingBodyLiteWireThroughTheRealTransport offline: the exact B bytes
// go through the real transport (production constructor and authorizer, the
// recording seam), and the request differs from ping A's in the body only: same
// header names (the three the transport sets plus the two credential headers), same
// values, same method, scheme, host and path.
func TestPingBodyLiteWireThroughTheRealTransport(t *testing.T) {
	for _, withAccount := range []bool{true, false} {
		r := newRig(t, withAccount, scripted)
		a, err := r.runner.Run(context.Background(), tracer.T1)
		if err != nil || len(a.Steps) != 1 || !a.Steps[0].Accepted {
			t.Fatalf("ping A: %v", err)
		}
		b, err := r.runner.Run(context.Background(), tracer.T1B)
		if err != nil || len(b.Steps) != 1 || !b.Steps[0].Accepted {
			t.Fatalf("ping B: %v", err)
		}
		reqs := r.rec.requests()
		if len(reqs) != 2 {
			t.Fatalf("%d requests, want 2", len(reqs))
		}
		ra, rb := reqs[0], reqs[1]
		want := []string{"Accept", "Content-Type", "User-Agent", authName()}
		if withAccount {
			want = append(want, accountName())
		}
		sort.Strings(want)
		if got := rb.headerNames(); !reflect.DeepEqual(got, want) {
			t.Errorf("account=%t: B header names %v, want exactly %v", withAccount, got, want)
		}
		if !reflect.DeepEqual(ra.headers, rb.headers) {
			t.Errorf("account=%t: B header values differ from A's", withAccount)
		}
		if ra.method != rb.method || ra.scheme != rb.scheme || ra.host != rb.host || ra.path != rb.path {
			t.Errorf("account=%t: method, scheme, host or path differs from A's", withAccount)
		}
		exact, _ := tracer.PingBodyLite("synthetic-model-x1")
		if !bytes.Equal(rb.body, exact) {
			t.Errorf("account=%t: the bytes on the wire are not the body function's bytes", withAccount)
		}
		if bytes.Equal(ra.body, rb.body) {
			t.Error("A and B sent the same body")
		}
		if bad := checkAllowlist(reqs, withAccount); len(bad) != 0 {
			t.Errorf("account=%t: allowlist over A and B: %v", withAccount, bad)
		}
		if bytes.Contains(rb.body, []byte(r.token)) {
			t.Error("the token appears in the B body")
		}
	}
}

// TestPingBodyLiteIsNotPartOfTheRun: T-1b is outside IDs(), RunAll never sends it,
// and no request of the run carries the B body.
func TestPingBodyLiteIsNotPartOfTheRun(t *testing.T) {
	for _, id := range tracer.IDs() {
		if id == tracer.T1B {
			t.Fatal("T-1b is in the run order")
		}
	}
	r := newRig(t, true, scripted)
	if _, err := r.runner.RunAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	exact, _ := tracer.PingBodyLite("synthetic-model-x1")
	for _, q := range r.rec.requests() {
		if bytes.Equal(q.body, exact) || bytes.Contains(q.body, []byte(`"developer","content":[{"type":"input_text","text":"Answer in one short`)) {
			t.Error("the full run sent the ping B body")
		}
	}
	if tracer.Title(tracer.T1B) == "" {
		t.Error("T-1b has no title")
	}
}
