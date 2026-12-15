package gates

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// The genuine-thinking oracle. It compares what a client was shown against what
// the upstream actually sent, byte for byte, so a stream or message that
// carries reasoning the upstream never produced fails, whatever code produced
// it.
//
// Rules, for one case (raw upstream bytes, client-visible bytes):
//
//  1. Every thinking text the client was shown occurs verbatim, after JSON
//     unescaping, inside a reasoning field of the raw upstream bytes. A whole
//     block's text must be one contiguous run of the raw reasoning text; every
//     delta must be a run of it too.
//  2. Every seal the client was shown (a signature value, a signature delta, a
//     redacted-thinking block) is accepted by the case's SealCheck, which decodes
//     the seal to item bytes and finds them in the raw upstream bytes with the
//     right kind and model. An upstream that has no seals (Ollama) sets no
//     SealCheck, and then any seal at all is a violation.
//
// The client bytes are either an Anthropic SSE stream or one JSON message body.
// Every wire spelling is built with Join so this file does not name them whole
// (the self-match rule in doc.go; no allowlist entry covers this file).

var (
	oSignature     = Join("signa", "ture")
	oSignatureDlt  = Join("signa", "ture_delta")
	oRedacted      = Join("redacted_", "thinking")
	oThinking      = "thinking"
	oThinkingDelta = "thinking_delta"
)

// OracleCase is one input of the oracle.
type OracleCase struct {
	// Name labels the case in a violation (a fixture name).
	Name string
	// Raw is the upstream response bytes: an SSE stream or a JSON body.
	Raw []byte
	// ReasoningKeys are the JSON object keys whose string values are the
	// upstream's reasoning text. Ollama: "thinking".
	ReasoningKeys []string
	// Out is what the client received: an SSE stream or one JSON message.
	Out []byte
	// SealCheck accepts one emitted seal (a signature value or redacted-thinking
	// data) against Raw, or returns why not. Nil means the upstream has no seals.
	SealCheck func(seal string, raw []byte) error
}

// OracleViolation is one failed rule. Line is the 1-based line of Out.
type OracleViolation struct {
	Case   string
	Line   int
	Detail string
}

// String renders the violation as "case:line: detail".
func (v OracleViolation) String() string {
	return fmt.Sprintf("%s:%d: %s", v.Case, v.Line, v.Detail)
}

// oracleItem is one thing the oracle checks, with where it was seen.
type oracleItem struct {
	line int
	kind string // "text", "seal"
	text string
	// block groups the deltas of one thinking block (SSE index), -1 for a message.
	block int
}

// CheckOracle runs the oracle over one case.
func CheckOracle(c OracleCase) []OracleViolation {
	var vs []OracleViolation
	reasoning := oracleRawReasoning(c.Raw, c.ReasoningKeys)
	items, perr := oracleItems(c.Out)
	if perr != nil {
		return []OracleViolation{{Case: c.Name, Line: 1, Detail: "client output is neither an SSE stream nor a JSON message: " + perr.Error()}}
	}
	blocks := map[int]*strings.Builder{}
	blockLine := map[int]int{}
	for _, it := range items {
		switch it.kind {
		case "text":
			if it.text != "" && !strings.Contains(reasoning, it.text) {
				vs = append(vs, OracleViolation{c.Name, it.line, "thinking text is not in any upstream reasoning field: " + oracleClip(it.text)})
			}
			if it.block >= 0 {
				if blocks[it.block] == nil {
					blocks[it.block] = &strings.Builder{}
					blockLine[it.block] = it.line
				}
				blocks[it.block].WriteString(it.text)
			}
		case "seal":
			if c.SealCheck == nil {
				vs = append(vs, OracleViolation{c.Name, it.line, "a seal reached the client but this upstream has none: " + oracleClip(it.text)})
				continue
			}
			if err := c.SealCheck(it.text, c.Raw); err != nil {
				vs = append(vs, OracleViolation{c.Name, it.line, "seal not backed by upstream item bytes: " + err.Error()})
			}
		}
	}
	for idx, sb := range blocks {
		if s := sb.String(); s != "" && !strings.Contains(reasoning, s) {
			vs = append(vs, OracleViolation{c.Name, blockLine[idx], "the thinking block's whole text is not one run of the upstream reasoning text: " + oracleClip(s)})
		}
	}
	oracleSortViolations(vs)
	return vs
}

func oracleClip(s string) string {
	const max = 48
	if len(s) > max {
		s = s[:max] + "..."
	}
	return fmt.Sprintf("%q", s)
}

func oracleSortViolations(vs []OracleViolation) {
	for i := 1; i < len(vs); i++ {
		for j := i; j > 0 && vs[j].Line < vs[j-1].Line; j-- {
			vs[j], vs[j-1] = vs[j-1], vs[j]
		}
	}
}

// oracleRawReasoning joins the string values of the reasoning keys found anywhere in
// the raw upstream bytes, in order. Each SSE data line and a whole JSON body are
// decoded as JSON, so the text is the unescaped value.
func oracleRawReasoning(raw []byte, keys []string) string {
	want := map[string]bool{}
	for _, k := range keys {
		want[k] = true
	}
	var sb strings.Builder
	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			// Visit keys in a stable order so the joined text is deterministic.
			for _, k := range oracleSortedKeys(x) {
				if s, ok := x[k].(string); ok && want[k] {
					sb.WriteString(s)
					continue
				}
				walk(x[k])
			}
		case []any:
			for _, e := range x {
				walk(e)
			}
		}
	}
	for _, doc := range oracleJSONDocs(raw) {
		walk(doc)
	}
	return sb.String()
}

func oracleSortedKeys(m map[string]any) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	for i := 1; i < len(ks); i++ {
		for j := i; j > 0 && ks[j] < ks[j-1]; j-- {
			ks[j], ks[j-1] = ks[j-1], ks[j]
		}
	}
	return ks
}

// oracleJSONDocs returns the JSON documents in b: each "data:" line of an SSE stream,
// or the whole body when it is one JSON value. Undecodable lines are skipped.
func oracleJSONDocs(b []byte) []any {
	var docs []any
	t := bytes.TrimSpace(b)
	if len(t) > 0 && (t[0] == '{' || t[0] == '[') {
		var v any
		if json.Unmarshal(t, &v) == nil {
			return []any{v}
		}
	}
	for _, line := range bytes.Split(b, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		var v any
		if json.Unmarshal(bytes.TrimSpace(line[5:]), &v) == nil {
			docs = append(docs, v)
		}
	}
	return docs
}

// oracleItems extracts the thinking texts and seals the client was shown, with
// their Out line numbers.
func oracleItems(out []byte) ([]oracleItem, error) {
	t := bytes.TrimSpace(out)
	if len(t) == 0 {
		return nil, nil
	}
	var items []oracleItem
	if t[0] == '{' {
		var msg struct {
			Content []map[string]any `json:"content"`
		}
		if err := json.Unmarshal(t, &msg); err != nil {
			return nil, err
		}
		for _, blk := range msg.Content {
			switch blk["type"] {
			case oThinking:
				if s, _ := blk[oThinking].(string); s != "" {
					items = append(items, oracleItem{line: 1, kind: "text", text: s, block: -1})
				}
				if s, _ := blk[oSignature].(string); s != "" {
					items = append(items, oracleItem{line: 1, kind: "seal", text: s})
				}
			case oRedacted:
				s, _ := blk["data"].(string)
				items = append(items, oracleItem{line: 1, kind: "seal", text: s})
			}
		}
		return items, nil
	}
	if !bytes.Contains(out, []byte("data:")) {
		return nil, fmt.Errorf("no data lines and not a JSON object")
	}
	for i, line := range bytes.Split(out, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		var ev struct {
			Type         string         `json:"type"`
			Index        int            `json:"index"`
			ContentBlock map[string]any `json:"content_block"`
			Delta        map[string]any `json:"delta"`
		}
		if json.Unmarshal(bytes.TrimSpace(line[5:]), &ev) != nil {
			continue
		}
		ln := i + 1
		switch ev.Type {
		case "content_block_start":
			switch ev.ContentBlock["type"] {
			case oThinking:
				if s, _ := ev.ContentBlock[oThinking].(string); s != "" {
					items = append(items, oracleItem{line: ln, kind: "text", text: s, block: ev.Index})
				}
				if s, _ := ev.ContentBlock[oSignature].(string); s != "" {
					items = append(items, oracleItem{line: ln, kind: "seal", text: s})
				}
			case oRedacted:
				s, _ := ev.ContentBlock["data"].(string)
				items = append(items, oracleItem{line: ln, kind: "seal", text: s})
			}
		case "content_block_delta":
			switch ev.Delta["type"] {
			case oThinkingDelta:
				if s, _ := ev.Delta[oThinking].(string); s != "" {
					items = append(items, oracleItem{line: ln, kind: "text", text: s, block: ev.Index})
				}
			case oSignatureDlt:
				s, _ := ev.Delta[oSignature].(string)
				items = append(items, oracleItem{line: ln, kind: "seal", text: s})
			}
		}
	}
	return items, nil
}
