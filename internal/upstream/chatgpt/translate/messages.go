package translate

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/prompted-labs/prompted-gateway/internal/upstream"
	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/seal"
)

// The wire item shapes. Field order is fixed by struct order.

type textPart struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type imagePart struct {
	Type     string `json:"type"`
	ImageURL string `json:"image_url"`
}

type messageItem struct {
	Type    string `json:"type"`
	Role    string `json:"role"`
	Content []any  `json:"content"`
}

type functionCallItem struct {
	Type      string `json:"type"`
	CallID    string `json:"call_id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type functionOutputItem struct {
	Type   string `json:"type"`
	CallID string `json:"call_id"`
	Output string `json:"output"`
}

// item is one element of the "input" array. A reasoning item carries the
// sealed bytes in raw and is written verbatim; every other item is v.
type item struct {
	v         any
	raw       []byte
	reasoning bool
}

// buildInput turns the history into input items, in order, and counts the
// reasoning blocks that did not become an item.
func buildInput(msgs []upstream.Message, opt Options) ([]item, int, error) {
	items := make([]item, 0, len(msgs))
	dropped := 0
	for _, m := range msgs {
		its, d, err := buildMessage(m, opt)
		if err != nil {
			return nil, 0, err
		}
		items = append(items, its...)
		dropped += d
	}
	return items, dropped, nil
}

// buildMessage projects one message. All function_call_output items come
// first, in block order; the remaining blocks follow in block order, with
// consecutive text-like blocks forming one message item.
func buildMessage(m upstream.Message, opt Options) ([]item, int, error) {
	var textType, role string
	switch m.Role {
	case upstream.RoleUser:
		textType, role = "input_text", "user"
	case upstream.RoleSystem:
		textType, role = "input_text", "developer"
	case upstream.RoleAssistant:
		textType, role = "output_text", "assistant"
	default:
		return nil, 0, errInternal()
	}

	var out []item
	for _, b := range m.Content {
		if b.Type != upstream.BlockToolResult {
			continue
		}
		out = append(out, item{v: functionOutputItem{
			Type: "function_call_output", CallID: b.ToolUseID, Output: resultText(b.Content),
		}})
	}

	dropped := 0
	var parts []any
	flush := func() {
		if len(parts) > 0 {
			out = append(out, item{v: messageItem{Type: "message", Role: role, Content: parts}})
			parts = nil
		}
	}
	for _, b := range m.Content {
		switch b.Type {
		case upstream.BlockText:
			if b.Text != "" {
				parts = append(parts, textPart{Type: textType, Text: b.Text})
			}
		case upstream.BlockDocument:
			// checkRefusals has admitted only an uncited text source.
			if b.Source.Text != "" {
				parts = append(parts, textPart{Type: textType, Text: b.Source.Text})
			}
		case upstream.BlockImage:
			if m.Role == upstream.RoleAssistant {
				// An assistant turn has no image part in the Responses input.
				return nil, 0, upstream.NewError(upstream.MsgSourceUnsupported)
			}
			parts = append(parts, imagePart{
				Type:     "input_image",
				ImageURL: "data:" + b.Source.MediaType + ";base64," + b.Source.Data,
			})
		case upstream.BlockToolUse:
			args, err := arguments(b.Input)
			if err != nil {
				return nil, 0, err
			}
			flush()
			out = append(out, item{v: functionCallItem{
				Type: "function_call", CallID: b.ID, Name: b.Name, Arguments: args,
			}})
		case upstream.BlockToolResult:
			// Already emitted, first.
		case upstream.BlockThinking, upstream.BlockRedactedThinking:
			raw := replayable(b, m.Role, opt)
			if raw == nil {
				dropped++
				continue
			}
			flush()
			out = append(out, item{raw: raw, reasoning: true})
		default:
			return nil, 0, errInternal()
		}
	}
	flush()

	out, orphans := dropOrphans(out)
	return out, dropped + orphans, nil
}

// replayable returns the sealed item bytes of a reasoning block, or nil when
// the block must be dropped: replay off, not an assistant turn, unsigned,
// foreign, undecodable, oversize, or sealed by another model.
func replayable(b upstream.Block, role upstream.Role, opt Options) []byte {
	if !opt.ReplayReasoning || role != upstream.RoleAssistant {
		return nil
	}
	value := b.Signature
	if b.Type == upstream.BlockRedactedThinking {
		value = b.Data
	}
	if value == "" {
		return nil
	}
	raw, err := seal.Decode(value, opt.Model)
	if err != nil {
		return nil
	}
	return bytes.TrimSpace(raw)
}

// dropOrphans removes every reasoning item of one turn that is not followed,
// within the same turn, by a message or function_call item, and returns the
// number removed. A reasoning item with nothing after it in its turn is an
// orphan and is never replayed.
func dropOrphans(its []item) ([]item, int) {
	followed := false
	keep := make([]bool, len(its))
	orphans := 0
	for i := len(its) - 1; i >= 0; i-- {
		if its[i].reasoning {
			if !followed {
				orphans++
				continue
			}
			keep[i] = true
			continue
		}
		switch its[i].v.(type) {
		case messageItem, functionCallItem:
			followed = true
		}
		keep[i] = true
	}
	if orphans == 0 {
		return its, 0
	}
	out := make([]item, 0, len(its)-orphans)
	for i, it := range its {
		if keep[i] {
			out = append(out, it)
		}
	}
	return out, orphans
}

// arguments renders a tool_use input as the function_call arguments string:
// the input JSON, compacted; "{}" when it is empty or null.
func arguments(in json.RawMessage) (string, error) {
	t := bytes.TrimSpace(in)
	if len(t) == 0 || string(t) == "null" {
		return "{}", nil
	}
	var b bytes.Buffer
	if err := json.Compact(&b, t); err != nil {
		return "", errInternal()
	}
	return b.String(), nil
}

// resultText renders tool_result content as the output string: text parts
// (and text documents) joined by a newline; "" when there is none. is_error is
// not looked at: the content is sent as it came.
func resultText(content []upstream.Block) string {
	texts := make([]string, 0, len(content))
	for _, b := range content {
		switch b.Type {
		case upstream.BlockText:
			texts = append(texts, b.Text)
		case upstream.BlockDocument:
			texts = append(texts, b.Source.Text)
		}
	}
	return strings.Join(texts, "\n")
}
