package translate

import (
	"encoding/json"
	"strings"

	"github.com/prompted-labs/prompted-gateway/internal/upstream"
)

// checkRefusals returns the first typed refusal, before anything is built.
// It mirrors the Ollama projection's refusals and adds the one the Responses
// body cannot carry: an image inside a tool result.
func checkRefusals(req *upstream.Request) error {
	if nonEmptyJSON(req.MCPServers) {
		return upstream.NewError(upstream.MsgMCPUnsupported)
	}
	for _, b := range req.System.Blocks {
		if b.Type != upstream.BlockText {
			return upstream.NewError(upstream.MsgSourceUnsupported)
		}
	}
	for _, m := range req.Messages {
		if err := checkBlocks(m.Content, false); err != nil {
			return err
		}
	}
	return nil
}

// checkBlocks checks one block list. nested is true inside a tool result,
// where an image cannot be carried (the output is a string) and a tool block
// has no place.
func checkBlocks(bs []upstream.Block, nested bool) error {
	for _, b := range bs {
		switch b.Type {
		case upstream.BlockImage:
			if nested || b.Source == nil {
				return upstream.NewError(upstream.MsgSourceUnsupported)
			}
			switch b.Source.Kind {
			case upstream.SourceBase64:
				if b.Source.MediaType == "" || b.Source.Data == "" {
					return upstream.NewError(upstream.MsgSourceUnsupported)
				}
			case upstream.SourceURL:
				return upstream.NewError(upstream.MsgURLImageUnsupported)
			default:
				return upstream.NewError(upstream.MsgSourceUnsupported)
			}
		case upstream.BlockDocument:
			if b.Source == nil {
				return upstream.NewError(upstream.MsgSourceUnsupported)
			}
			switch b.Source.Kind {
			case upstream.SourceText:
			case upstream.SourceURL:
				return upstream.NewError(upstream.MsgURLImageUnsupported)
			case upstream.SourceBase64:
				if isPDF(b.Source.MediaType) {
					return upstream.NewError(upstream.MsgPDFUnsupported)
				}
				return upstream.NewError(upstream.MsgSourceUnsupported)
			default:
				return upstream.NewError(upstream.MsgSourceUnsupported)
			}
			if b.Citations {
				return upstream.NewError(upstream.MsgCitationsUnsupported)
			}
		case upstream.BlockToolUse, upstream.BlockToolResult:
			if nested {
				return upstream.NewError(upstream.MsgSourceUnsupported)
			}
			if b.Type == upstream.BlockToolResult {
				if err := checkBlocks(b.Content, true); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func isPDF(mediaType string) bool {
	mt := strings.ToLower(strings.TrimSpace(mediaType))
	if i := strings.IndexByte(mt, ';'); i >= 0 {
		mt = strings.TrimSpace(mt[:i])
	}
	return mt == "application/pdf"
}

// nonEmptyJSON reports whether raw carries a value other than absent, null, an
// empty array or an empty object.
func nonEmptyJSON(raw json.RawMessage) bool {
	switch strings.TrimSpace(string(raw)) {
	case "", "null", "[]", "{}":
		return false
	}
	return true
}
