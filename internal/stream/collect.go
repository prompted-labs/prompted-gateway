package stream

import (
	"errors"
	"io"
	"strings"
)

// CollectedBlock is one fully assembled content block.
type CollectedBlock struct {
	Kind BlockKind
	// Text is the text or thinking text (all deltas concatenated, byte for byte).
	Text string
	// Material is the block's sealed value: a thinking block's seal, or the data
	// of a redacted-thinking block.
	Material ReasoningMaterial
	// ToolID, ToolName and ToolInput (the partial JSON concatenated verbatim) are
	// set for BlockToolUse.
	ToolID, ToolName, ToolInput string
}

// Collected is a whole turn read from a Source.
type Collected struct {
	Blocks     []CollectedBlock
	Usage      Usage
	StopReason string
}

// Collect reads src to its terminal stop and returns the assembled turn. It is
// the non-streamed read path (translate.Assemble); the streamed path is Relay.
// It enforces the SAME protocol rules as Relay.handle (one open block, deltas
// match the open block kind, no stop with a block open, no EOF without a stop),
// so a source that would produce an error event when streamed produces the same
// typed error here. It has no timers and writes nothing: a non-streamed
// request has no commit deadline and no pings.
func Collect(src Source) (Collected, error) {
	var out Collected
	var cur *CollectedBlock
	var tool strings.Builder
	var text strings.Builder
	sealed := false

	closeCur := func() {
		if cur == nil {
			return
		}
		switch cur.Kind {
		case BlockText, BlockThinking:
			cur.Text = text.String()
		case BlockToolUse:
			cur.ToolInput = tool.String()
		}
		out.Blocks = append(out.Blocks, *cur)
		cur = nil
		text.Reset()
		tool.Reset()
	}

	for {
		ev, err := src.Next()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return Collected{}, &TruncatedError{}
			}
			return Collected{}, closed(err)
		}
		switch ev.Type {
		case EvBlockStart:
			if cur != nil {
				return Collected{}, &ProtocolError{}
			}
			b := CollectedBlock{Kind: ev.Block}
			switch ev.Block {
			case BlockText, BlockThinking:
			case BlockRedactedThinking:
				if !ev.Material.Present() {
					return Collected{}, &ProtocolError{}
				}
				b.Material = ev.Material
			case BlockToolUse:
				if ev.ToolID == "" || ev.ToolName == "" {
					return Collected{}, &ProtocolError{}
				}
				b.ToolID, b.ToolName = ev.ToolID, ev.ToolName
			default:
				return Collected{}, &ProtocolError{}
			}
			sealed = false
			cur = &b
		case EvTextDelta:
			if cur == nil || cur.Kind != BlockText {
				return Collected{}, &ProtocolError{}
			}
			text.WriteString(ev.Text)
		case EvThinkingDelta:
			if cur == nil || cur.Kind != BlockThinking || sealed {
				return Collected{}, &ProtocolError{}
			}
			text.WriteString(ev.Text)
		case EvReasoningMaterial:
			if cur == nil || cur.Kind != BlockThinking || sealed || !ev.Material.Present() {
				return Collected{}, &ProtocolError{}
			}
			sealed = true
			cur.Material = ev.Material
		case EvToolInputDelta:
			if cur == nil || cur.Kind != BlockToolUse {
				return Collected{}, &ProtocolError{}
			}
			tool.WriteString(ev.Text)
		case EvBlockStop:
			if cur == nil {
				return Collected{}, &ProtocolError{}
			}
			closeCur()
		case EvUsage:
			mergeUsage(&out.Usage, ev.Usage)
		case EvStop:
			if cur != nil || ev.StopReason == "" {
				return Collected{}, &ProtocolError{}
			}
			out.StopReason = ev.StopReason
			return out, nil
		case EvError:
			if ev.Err == nil {
				return Collected{}, &ProtocolError{}
			}
			return Collected{}, closed(ev.Err)
		default:
			return Collected{}, &ProtocolError{}
		}
	}
}
