package stream

import (
	"errors"
	"io"
	"sync"
)

// This file is the upstream-neutral event currency: the
// names Event, Source and Relay are what every upstream adapter produces and
// the relay consumes.

// EventType classifies a neutral Event.
type EventType int

const (
	// EvInvalid is the zero value; a decoder never emits it. The relay treats it
	// as a protocol violation.
	EvInvalid EventType = iota
	// EvBlockStart opens exactly one content block (Block, plus ToolID/ToolName
	// for tool_use, plus Material for a redacted block).
	EvBlockStart
	// EvTextDelta carries text for the open text block.
	EvTextDelta
	// EvThinkingDelta carries upstream reasoning text for the open thinking block.
	EvThinkingDelta
	// EvReasoningMaterial carries the opaque sealed value for the open thinking
	// block (ChatGPT decoder only).
	EvReasoningMaterial
	// EvToolInputDelta carries a partial JSON string, verbatim, for the open
	// tool_use block.
	EvToolInputDelta
	// EvBlockStop closes the open block.
	EvBlockStop
	// EvUsage reports upstream usage counts (Anthropic semantics).
	EvUsage
	// EvStop is the TERMINAL event: the upstream's clean end carrying the
	// Anthropic stop reason. Nothing follows it.
	EvStop
	// EvError is a typed failure (an in-stream error after the commit point).
	EvError
)

// BlockKind is the kind of content block a BlockStart opens.
type BlockKind int

const (
	// BlockInvalid is the zero value.
	BlockInvalid BlockKind = iota
	// BlockText is a text block.
	BlockText
	// BlockThinking is a thinking block.
	BlockThinking
	// BlockRedactedThinking is a redacted-thinking block; it carries its
	// ReasoningMaterial in the BlockStart.
	BlockRedactedThinking
	// BlockToolUse is a tool_use block.
	BlockToolUse
)

// TextSource says where a ThinkingDelta's text came from.
type TextSource int

const (
	// TextRaw is raw upstream reasoning text (Ollama).
	TextRaw TextSource = iota
	// TextUpstreamSummary is the upstream's own summary of its reasoning
	// (ChatGPT).
	TextUpstreamSummary
)

// ReasoningMaterial is an opaque sealed value. It is constructible only through
// SealedMaterial, which only seal code may call (an AST test enforces this, because Go
// cannot restrict a constructor across packages). The zero value means "no material".
type ReasoningMaterial struct {
	v  string
	ok bool
}

// SealedMaterial wraps an already-encoded seal. Seal code only.
func SealedMaterial(encoded string) ReasoningMaterial {
	return ReasoningMaterial{v: encoded, ok: true}
}

// Present reports whether the value carries material.
func (m ReasoningMaterial) Present() bool { return m.ok }

// Encoded returns the sealed value. The relay writes it verbatim to the wire and
// never logs it.
func (m ReasoningMaterial) Encoded() string { return m.v }

// Usage is the Anthropic-semantics usage a decoder reports. A count
// is meaningful only when its Reported flag is set; -1 never appears here.
type Usage struct {
	InputTokens              int
	OutputTokens             int
	CacheReadInputTokens     int
	ReasoningTokens          int // log only; subset of OutputTokens
	InputReported            bool
	OutputReported           bool
	CacheReadInputReported   bool
	ReasoningTokensReported  bool
	CacheCreationInputTokens int // always 0; no upstream reports it
}

// Event is one neutral event. Only the fields named for its Type are meaningful.
// The currency carries no item key and no timer state.
type Event struct {
	Type EventType

	// BlockStart.
	Block    BlockKind
	ToolID   string // tool_use: the upstream tool id, verbatim
	ToolName string
	Material ReasoningMaterial // redacted BlockStart, or ReasoningMaterial event

	// TextDelta, ThinkingDelta, ToolInputDelta.
	Text       string
	TextSource TextSource // ThinkingDelta only

	// Usage.
	Usage Usage

	// Stop: an Anthropic stop_reason, already mapped by the adapter.
	StopReason string

	// Error: a typed error from the closed table (an upstream.Error).
	Err error
}

// Substantive reports whether e counts as the first substantive event of the
// commit-point rule: a block start or delta, a terminal event, or a
// failure. Usage alone is not substantive.
func (e Event) Substantive() bool {
	switch e.Type {
	case EvBlockStart, EvTextDelta, EvThinkingDelta, EvReasoningMaterial,
		EvToolInputDelta, EvStop, EvError:
		return true
	}
	return false
}

// Source yields neutral events in order. Next returns io.EOF exactly once after
// the terminal EvStop has been delivered, and a non-nil non-EOF error (normally
// an upstream.Error) for any failure. A decoder whose upstream ends without its
// terminal event must return an error, never io.EOF; the relay enforces
// the same rule defensively.
//
// A Source must be safe for Close to run while Next is blocked in another
// goroutine (the relay reads in a pump goroutine and closes on exit).
//
// Next must unblock when the context its adapter was opened with is cancelled
// (client disconnect). Close releases the underlying connection and is
// safe to call more than once.
type Source interface {
	Next() (Event, error)
	Close() error
}

// TypedError is implemented by upstream.Error. The relay reads it to fill the
// Result (error class and the charset-checked upstream code) without importing
// the upstream package.
type TypedError interface {
	error
	// ErrorClass is the closed error_class value.
	ErrorClass() string
	// UpstreamErrorCode is the charset-limited structured upstream code, or "".
	UpstreamErrorCode() string
}

// SliceSource is an in-memory Source over a fixed event list. After the list is
// exhausted it returns Final (io.EOF when nil). It exists for tests and for the
// read-ahead buffer.
type SliceSource struct {
	Events []Event
	Final  error
	mu     sync.Mutex
	i      int
	closed bool
}

// Next implements Source.
func (s *SliceSource) Next() (Event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return Event{}, errors.New("stream: source closed")
	}
	if s.i < len(s.Events) {
		ev := s.Events[s.i]
		s.i++
		return ev, nil
	}
	if s.Final != nil {
		return Event{}, s.Final
	}
	return Event{}, io.EOF
}

// Close implements Source.
func (s *SliceSource) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	return nil
}

// Prefixed returns a Source that replays buffered events before delegating to
// rest. Adapters use it to hand back the read-ahead without a wrapper
// that alters events.
func Prefixed(buffered []Event, rest Source) Source {
	return &prefixed{buf: buffered, rest: rest}
}

type prefixed struct {
	buf  []Event
	rest Source
}

func (p *prefixed) Next() (Event, error) {
	if len(p.buf) > 0 {
		ev := p.buf[0]
		p.buf = p.buf[1:]
		return ev, nil
	}
	return p.rest.Next()
}

func (p *prefixed) Close() error { return p.rest.Close() }
