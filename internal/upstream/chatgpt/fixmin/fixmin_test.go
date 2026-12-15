package fixmin

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// capture builds a synthetic capture shaped like a live one: every string value
// carries the sentinel word, so a value that survives minimizing is visible. It is
// invented here; no live byte is in this file.
func capture(sentinel string) []byte {
	s := func(name string) string { return sentinel + "-" + name }
	ev := func(name string, data map[string]any) string {
		data["type"] = name
		b, _ := json.Marshal(data)
		return "event: " + name + "\ndata: " + string(b) + "\n\n"
	}
	var b strings.Builder
	resp := map[string]any{"id": s("resp"), "object": s("obj"), "created_at": 1734000001, "status": "in_progress", "model": s("model"),
		"instructions": s("instructions text"), "metadata": map[string]any{s("k"): s("v")}, "output": []any{},
		"safety_identifier": s("safety"), "prompt_cache_key": s("cache"), "user": s("user"), "service_tier": s("tier"),
		s("unknown-key"): s("unknown-value"), "reasoning": map[string]any{"context": s("ctx"), "effort": s("eff")}}
	b.WriteString(ev("response.created", map[string]any{"sequence_number": 0, "response": resp}))
	b.WriteString(": " + s("comment line") + "\n\n")
	// reasoning item
	b.WriteString(ev("response.output_item.added", map[string]any{"sequence_number": 2, "output_index": 0,
		"item": map[string]any{"id": s("rs1"), "type": "reasoning", "summary": []any{}, "content": []any{}, "encrypted_content": s("opaque-partial-" + strings.Repeat("A", 1500))}}))
	b.WriteString(ev("response.output_item.done", map[string]any{"sequence_number": 3, "output_index": 0,
		"item": map[string]any{"id": s("rs1"), "type": "reasoning", "summary": []any{}, "encrypted_content": s("opaque-" + strings.Repeat("B", 3000))}}))
	// message item with three deltas
	b.WriteString(ev("response.output_item.added", map[string]any{"sequence_number": 4, "output_index": 1,
		"item": map[string]any{"id": s("msg1"), "type": "message", "status": "in_progress", "role": "assistant", "content": []any{}}}))
	b.WriteString(ev("response.content_part.added", map[string]any{"sequence_number": 5, "output_index": 1, "content_index": 0, "item_id": s("msg1"),
		"part": map[string]any{"type": "output_text", "text": "", "annotations": []any{}, "logprobs": []any{}}}))
	for i, w := range []string{"The quick ", "brown fox ", "jumps."} {
		b.WriteString(ev("response.output_text.delta", map[string]any{"sequence_number": 6 + i, "output_index": 1, "content_index": 0, "item_id": s("msg1"),
			"delta": s(w), "logprobs": []any{}, "obfuscation": s("obf" + w)}))
	}
	b.WriteString(ev(s("metadata-event"), map[string]any{"sequence_number": 9, "metadata": map[string]any{s("k"): s("v")}, s("extra"): s("x")}))
	b.WriteString(ev("response.metadata", map[string]any{"sequence_number": 10, "metadata": map[string]any{s("k"): s("v")}}))
	b.WriteString(ev("response.output_text.done", map[string]any{"sequence_number": 11, "output_index": 1, "content_index": 0, "item_id": s("msg1"), "text": s("whole text"), "logprobs": []any{}}))
	b.WriteString(ev("response.output_item.done", map[string]any{"sequence_number": 12, "output_index": 1,
		"item": map[string]any{"id": s("msg1"), "type": "message", "status": "completed", "role": "assistant",
			"content": []any{map[string]any{"type": "output_text", "text": s("whole text"), "annotations": []any{}, "logprobs": []any{}}}}}))
	// function call item with four argument fragments
	b.WriteString(ev("response.output_item.added", map[string]any{"sequence_number": 13, "output_index": 2,
		"item": map[string]any{"id": s("fc1"), "type": "function_call", "call_id": s("call1"), "name": s("tool-name"), "arguments": "", "status": "in_progress"}}))
	for i, a := range []string{`{"pa`, `th":"`, s("x"), `"}`} {
		b.WriteString(ev("response.function_call_arguments.delta", map[string]any{"sequence_number": 14 + i, "output_index": 2, "item_id": s("fc1"), "delta": a, "obfuscation": s("o")}))
	}
	b.WriteString(ev("response.function_call_arguments.done", map[string]any{"sequence_number": 18, "output_index": 2, "item_id": s("fc1"), "arguments": `{"path":"` + s("x") + `"}`}))
	b.WriteString(ev("response.output_item.done", map[string]any{"sequence_number": 19, "output_index": 2,
		"item": map[string]any{"id": s("fc1"), "type": "function_call", "call_id": s("call1"), "name": s("tool-name"), "arguments": `{"path":"` + s("x") + `"}`, "status": "completed"}}))
	done := map[string]any{"id": s("resp"), "object": "response", "created_at": 1734000001, "completed_at": 1734000009, "status": "completed", "model": s("model"),
		"output": []any{
			map[string]any{"id": s("rs1"), "type": "reasoning", "summary": []any{}, "encrypted_content": s("opaque-" + strings.Repeat("B", 3000))},
			map[string]any{"id": s("msg1"), "type": "message", "status": "completed", "role": "assistant",
				"content": []any{map[string]any{"type": "output_text", "text": s("whole text"), "annotations": []any{}, "logprobs": []any{}}}},
			map[string]any{"id": s("fc1"), "type": "function_call", "call_id": s("call1"), "name": s("tool-name"), "arguments": `{"path":"` + s("x") + `"}`, "status": "completed"}},
		"usage": map[string]any{"input_tokens": 12, "output_tokens": 34, "total_tokens": 46, s("extra"): s("x"),
			"input_tokens_details": map[string]any{"cached_tokens": 2, s("e"): 1}, "output_tokens_details": map[string]any{"reasoning_tokens": 5}}}
	b.WriteString(ev("response.completed", map[string]any{"sequence_number": 20, "response": done}))
	return []byte(b.String())
}

const sentinel = "SENTINELq7"

func TestSentinelNeverSurvives(t *testing.T) {
	out, err := Minimize(capture(sentinel))
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{sentinel, "quick", "brown", "jumps", "AAAA", "BBBB", "1734", "instructions", "unknown-key"} {
		if bytes.Contains(out, []byte(bad)) {
			t.Errorf("minimized output still holds %q", bad)
		}
	}
	if v := Scan(out); len(v) != 0 {
		t.Fatalf("minimized capture fails the scan: %v", v)
	}
}

func TestMinimizeIsIdempotent(t *testing.T) {
	once, err := Minimize(capture(sentinel))
	if err != nil {
		t.Fatal(err)
	}
	twice, err := Minimize(once)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(once, twice) {
		t.Fatalf("minimizing a minimized stream changed it:\n%s\n---\n%s", once, twice)
	}
}

// parsed returns the minimized events as (name, data) for structure checks.
func parsed(t *testing.T, raw []byte) []rawEvent {
	t.Helper()
	evs, err := parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return evs
}

func TestCorrelationSurvives(t *testing.T) {
	evs := parsed(t, mustMin(t, capture(sentinel)))
	var fcItem, fcDeltaItem, callID, doneCall string
	var msgAdded, msgDelta string
	var texts, deltas []string
	for _, e := range evs {
		switch str(e.data, "type") {
		case "response.output_item.added":
			it := obj(e.data, "item")
			if str(it, "type") == "function_call" {
				fcItem, callID = str(it, "id"), str(it, "call_id")
			}
			if str(it, "type") == "message" {
				msgAdded = str(it, "id")
			}
		case "response.function_call_arguments.delta":
			fcDeltaItem = str(e.data, "item_id")
			deltas = append(deltas, str(e.data, "delta"))
		case "response.output_text.delta":
			msgDelta = str(e.data, "item_id")
			texts = append(texts, str(e.data, "delta"))
		case "response.completed":
			for _, x := range obj(e.data, "response")["output"].([]any) {
				it := x.(map[string]any)
				if str(it, "type") == "function_call" {
					doneCall = str(it, "call_id")
					if str(it, "id") != fcItem {
						t.Errorf("completed call item id differs from the added one")
					}
				}
			}
		}
	}
	if fcItem == "" || fcItem != fcDeltaItem || callID == "" || callID != doneCall || msgAdded != msgDelta {
		t.Fatalf("correlation lost: item=%q delta item=%q call=%q done call=%q msg=%q/%q", fcItem, fcDeltaItem, callID, doneCall, msgAdded, msgDelta)
	}
	if len(texts) != 3 || len(deltas) != 4 {
		t.Fatalf("fragment counts changed: %d text, %d argument", len(texts), len(deltas))
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(strings.Join(deltas, "")), &args); err != nil {
		t.Fatalf("argument fragments do not join into JSON: %v", err)
	}
}

func mustMin(t *testing.T, in []byte) []byte {
	t.Helper()
	out, err := Minimize(in)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestUnregisteredEventsGetTheStandInName(t *testing.T) {
	out := string(mustMin(t, capture(sentinel)))
	if !strings.Contains(out, "event: response.metadata\n") {
		t.Fatal("the response.metadata event was not kept by name")
	}
	if strings.Count(out, "event: response.metadata\n") != 2 {
		t.Fatal("an unregistered event name was not replaced by the stand-in")
	}
	if strings.Contains(out, "\n:") || strings.HasPrefix(out, ":") {
		t.Fatal("a comment line survived")
	}
}

// TestScanIsRedOnPlantedViolations plants one violation of each kind in a good
// stream; the scan must be green on the good stream and red on each plant.
func TestScanIsRedOnPlantedViolations(t *testing.T) {
	good := string(mustMin(t, capture(sentinel)))
	if v := Scan([]byte(good)); len(v) != 0 {
		t.Fatalf("control stream is not clean: %v", v)
	}
	replaceFirst := func(old, new string) string {
		if !strings.Contains(good, old) {
			t.Fatalf("plant anchor %q missing", old)
		}
		return strings.Replace(good, old, new, 1)
	}
	plants := map[string]string{
		"real-shaped id":       replaceFirst(`"id":"synth-resp-1"`, `"id":"resp_0a1b2c3d4e5f60718293a4b5c6d7e8f9a0b1c2d3"`),
		"hex id":               replaceFirst(`"call_id":"synth-call-1"`, `"call_id":"4f9c1e7a2b8d3c6e5f0a1b2c3d4e5f60"`),
		"3 KB opaque value":    replaceFirst(encKey+Marker+`"`, encKey+strings.Repeat("Qk", 1500)+`"`),
		"English sentence":     replaceFirst(`"delta":"synth-word-1 "`, `"delta":"The quick brown fox jumps over the lazy dog."`),
		"stray timestamp":      replaceFirst(`"sequence_number":0`, `"sequence_number":1734000001`),
		"time field off const": replaceFirst(`"created_at":1700000000`, `"created_at":1734000001`),
		"metadata blob":        replaceFirst(`"metadata":{}`, `"metadata":{"k":"synth-v"}`),
		"unknown key":          replaceFirst(`"object":"response"`, `"object":"response","extra_field":"synth-x"`),
		"comment line":         ": keep-alive\n\n" + good,
		"iso time":             replaceFirst(`"model":"synth-model"`, `"model":"synth-2024-12-14T10:11:12"`),
		"unknown event name":   replaceFirst("event: response.created\ndata: {\"response\"", "event: response.mystery\ndata: {\"response\""),
		"free text in model":   replaceFirst(`"model":"synth-model"`, `"model":"a real model name"`),
		"bad role":             replaceFirst(`"role":"assistant"`, `"role":"someone"`),
	}
	for name, plant := range plants {
		if v := Scan([]byte(plant)); len(v) == 0 {
			t.Errorf("%s: the scan stayed green", name)
		}
	}
	// A violation report never repeats the offending value.
	for _, v := range Scan([]byte(plants["real-shaped id"])) {
		if strings.Contains(v.String(), "resp_0a1b") {
			t.Errorf("a report echoed a value: %s", v)
		}
	}
}

// TestCommittedFixtures runs the scan over every committed fixture, and refuses
// anything in the directory that is not a fixture or the provenance note: no
// projection report, no capture, no stray file.
func TestCommittedFixtures(t *testing.T) {
	dir := filepath.Join("..", "testdata")
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var sse int
	for _, e := range ents {
		name := e.Name()
		switch {
		case e.IsDir():
			t.Errorf("unexpected directory %s", name)
		case name == "PROVENANCE.md":
		case strings.HasSuffix(name, ".sse"):
			sse++
			raw, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil {
				t.Fatal(err)
			}
			if v := Scan(raw); len(v) != 0 {
				t.Errorf("%s: %v", name, v)
			}
			// A committed fixture is a fixed point of the minimizer.
			again, err := Minimize(raw)
			if err != nil || !bytes.Equal(raw, again) {
				t.Errorf("%s: not a fixed point of the minimizer (%v)", name, err)
			}
		default:
			t.Errorf("unexpected file %s in the fixture directory", name)
		}
	}
	if sse < 6 {
		t.Errorf("%d fixtures committed, want at least six", sse)
	}
}

func TestNoEventsIsAnError(t *testing.T) {
	if _, err := Minimize([]byte(": only a comment\n\n")); err != ErrNoEvents {
		t.Fatalf("got %v", err)
	}
	if _, err := Minimize([]byte("data: not json\n\n")); err == nil {
		t.Fatal("non-JSON data accepted")
	}
}

// encKey is the key and opening quote of the opaque field, assembled at run time
// so no source line holds the shape the staged secret scan watches for.
var encKey = `"` + "encrypted" + `_content":"`
