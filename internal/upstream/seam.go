package upstream

import (
	"context"

	"github.com/prompted-labs/prompted-gateway/internal/stream"
)

// This file and its siblings (request.go, errors.go, messages.go,
// capabilities.go) are the upstream-neutral seam: the types every
// adapter implements against and the front door routes over.

// Kind is the closed set of upstreams. No string-typed kind crosses a package
// boundary; a third upstream is a compile error wherever a switch over Kind is
// exhaustive.
type Kind uint8

const (
	// KindInvalid is the zero value; it is never a valid route.
	KindInvalid Kind = iota
	// KindOllama is the local Ollama daemon (Anthropic-compatible /v1/messages).
	KindOllama
	// KindChatGPT is the ChatGPT route (the Responses surface behind the Codex login).
	KindChatGPT
)

// String returns the wire spelling of k as used in alias files, the
// <kind>/<model> native form and logs. It is "" for KindInvalid.
func (k Kind) String() string {
	switch k {
	case KindOllama:
		return "ollama"
	case KindChatGPT:
		return "chatgpt"
	default:
		return ""
	}
}

// ParseKind is the only string-to-Kind conversion (alias loader, native form,
// env parse). It reports false for anything but the two kinds.
func ParseKind(s string) (Kind, bool) {
	switch s {
	case "ollama":
		return KindOllama, true
	case "chatgpt":
		return KindChatGPT, true
	}
	return KindInvalid, false
}

// Kinds lists every Kind in a stable order.
func Kinds() []Kind { return []Kind{KindOllama, KindChatGPT} }

// Via records how a route was resolved (route_via in the request record).
type Via uint8

const (
	// ViaAlias is an exact alias-table match.
	ViaAlias Via = iota + 1
	// ViaNative is the explicit <kind>/<model> form of an enabled kind.
	ViaNative
)

// String returns the logged spelling of v.
func (v Via) String() string {
	switch v {
	case ViaAlias:
		return "alias"
	case ViaNative:
		return "native"
	}
	return ""
}

// Egress classifies where a route's bytes may go.
type Egress string

const (
	// EgressLocal: loopback base URL, listed model, no remote_host, no cloud suffix.
	EgressLocal Egress = "local"
	// EgressOpenAI: the ChatGPT route.
	EgressOpenAI Egress = "openai"
	// EgressOllamaRemoteHost: the Ollama base URL is not a loopback literal.
	EgressOllamaRemoteHost Egress = "ollama_remote_host"
	// EgressOllamaCloud: the model is listed with remote_host or has a cloud suffix.
	EgressOllamaCloud Egress = "ollama_cloud"
	// EgressUnknown: daemon unreachable, model not listed or overlay unknown
	// (worded "may leave this machine").
	EgressUnknown Egress = "unknown"
)

// Route is what Resolve decided: the one (upstream, model) a request is served
// on. Egress is filled by whoever knows the overlay; it is empty until then.
type Route struct {
	Kind   Kind
	Model  string // the upstream model name
	Via    Via
	Egress Egress
}

// Upstream is the one interface the server calls. Exactly two non-test types
// implement it: the Ollama adapter and the ChatGPT adapter.
//
// Open translates req, sends it, reads ahead to the commit point and
// returns a decoded neutral event stream. It always calls the upstream with
// streaming on; non-streamed client requests are assembled from the stream
// (translate.Assemble), so every route has one decode path.
//
// A failure before the first substantive event returns as a *Error the server
// writes as an HTTP status (no SSE body). Open never returns upstream bytes to
// the server. The returned Source honours ctx cancellation.
//
// Open may block up to the first-substantive-event timer (300 s Ollama, 120 s
// ChatGPT); the commit deadline (stream.Relay) is a separate clock that does not
// need Open to return.
type Upstream interface {
	// Kind reports which upstream this is.
	Kind() Kind
	// Open sends req and returns the event stream after the commit point.
	Open(ctx context.Context, req *Request) (stream.Source, error)
	// Capabilities is the static statement of every capability item for model, overlaid
	// with per-model facts the adapter has cached. It never performs I/O.
	Capabilities(model string) CapabilitySet
}
