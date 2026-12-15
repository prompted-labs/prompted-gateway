package upstream

import (
	"fmt"
	"net/http"
	"sort"

	"github.com/prompted-labs/prompted-gateway/internal/envelope"
)

// MessageID names one row of the closed client-message table.
// Every client-visible message the seam produces is a row here; nothing else can
// reach a client through an *Error. A row's text is a fixed format string whose
// arguments are values the gateway itself validated (a host:port from the
// validated base URL, an alias model that passed load-time validation, a model
// name that passed Resolve's name validation), never upstream text.
type MessageID string

// Ollama rows.
const (
	MsgOllamaUnreachable  MessageID = "ollama_unreachable"   // arg: host:port
	MsgOllamaTimeout      MessageID = "ollama_timeout"       // arg: host:port
	MsgOllamaModelMissing MessageID = "ollama_model_missing" // arg: upstream model
	MsgOllama4xx          MessageID = "ollama_4xx"
	MsgOllama5xx          MessageID = "ollama_5xx"
	// MsgOllamaProtocol is a well-formed response whose stop value or terminal
	// shape the gateway does not map.
	MsgOllamaProtocol MessageID = "ollama_protocol"
	// MsgOllamaTruncated is a stream that ended without its terminal event.
	MsgOllamaTruncated MessageID = "ollama_truncated"
	// MsgStreamCap is a stream or event over a size or count bound.
	MsgStreamCap MessageID = "stream_cap"
)

// ChatGPT rows. The texts are fixed: no argument, no
// upstream text, no store value, no path. Row selection is apierr's; the rows
// live here because this table is the one closed table (a row is never added
// anywhere else).
const (
	// MsgChatGPTLoginExpired is the login-expired error (authentication_error, 401,
	// x-should-retry: false): the store is expired, or the upstream rejected it
	// and the re-read found nothing new.
	MsgChatGPTLoginExpired MessageID = "chatgpt_login_expired"
	// MsgChatGPTLoginUnusable is a store that became unusable after startup.
	MsgChatGPTLoginUnusable MessageID = "chatgpt_login_unusable"
	// MsgChatGPTForbidden is an upstream 403.
	MsgChatGPTForbidden MessageID = "chatgpt_forbidden"
	// MsgChatGPTThinkingSignature is a replayed reasoning item the upstream
	// rejected (the capability_rejected token Claude Code recognises).
	MsgChatGPTThinkingSignature MessageID = "chatgpt_thinking_signature"
	// MsgChatGPTUsageLimit is a plan or credit limit class.
	MsgChatGPTUsageLimit MessageID = "chatgpt_usage_limit"
	// MsgChatGPTRateLimited is any other 429 or overload class.
	MsgChatGPTRateLimited MessageID = "chatgpt_rate_limited"
	// MsgChatGPT5xx is an upstream 5xx.
	MsgChatGPT5xx MessageID = "chatgpt_5xx"
	// MsgChatGPT4xx is any other upstream 4xx.
	MsgChatGPT4xx MessageID = "chatgpt_4xx"
	// MsgChatGPTUnreachable and MsgChatGPTTimeout are no-connection and timer
	// failures.
	MsgChatGPTUnreachable MessageID = "chatgpt_unreachable"
	MsgChatGPTTimeout     MessageID = "chatgpt_timeout"
)

// Neutral stream rows. Their texts are copied by the stream package
// (stream.ProtocolMessage, stream.TruncatedMessage); a test keeps them equal.
const (
	MsgUpstreamProtocol  MessageID = "upstream_protocol"
	MsgUpstreamTruncated MessageID = "upstream_truncated"
)

// Gateway-owned rows: routing and request refusals.
const (
	MsgModelNameInvalid MessageID = "model_name_invalid"
	MsgModelUnknown     MessageID = "model_unknown" // arg: validated requested name
	MsgNativeOffOllama  MessageID = "native_off_ollama"
	MsgNativeOffChatGPT MessageID = "native_off_chatgpt"
	MsgBodyTooLarge     MessageID = "body_too_large" // arg: limit label, for example "32 MiB"

	MsgPDFUnsupported       MessageID = "pdf_unsupported"
	MsgURLImageUnsupported  MessageID = "url_image_unsupported"
	MsgCitationsUnsupported MessageID = "citations_unsupported"
	MsgMCPUnsupported       MessageID = "mcp_servers_unsupported"
	MsgSourceUnsupported    MessageID = "source_unsupported"
	// MsgImagesUnsupportedModel is the refusal for an image sent to a model
	// whose known overlay lacks vision.
	MsgImagesUnsupportedModel MessageID = "images_unsupported_model"
	// MsgOllamaNotChat and MsgOllamaNoTools are the overlay preflight refusals:
	// a model whose known overlay lacks completion, or lacks tools
	// while the request carries tools. Both are issued before any inference call.
	MsgOllamaNotChat MessageID = "ollama_not_chat"
	MsgOllamaNoTools MessageID = "ollama_no_tools"
	// MsgPromptTooLong is the overflow preflight. Its text is
	// the capability_rejected token Claude Code recognizes as "prompt too long" and
	// compacts on; nothing else is added to it.
	MsgPromptTooLong MessageID = "prompt_too_long"
)

// Client-auth 401 rows, one per auth_reject_reason. Each text is
// one ASCII sentence with no interpolation.
const (
	MsgAuthMissing         MessageID = "auth_missing"
	MsgAuthUnrecognized    MessageID = "auth_unrecognized"
	MsgAuthMode2Disabled   MessageID = "auth_mode2_disabled"
	MsgAuthMode2Origin     MessageID = "auth_mode2_origin"
	MsgAuthMode2ProxyHdr   MessageID = "auth_mode2_proxy_header"
	MsgAuthMode2Host       MessageID = "auth_mode2_host"
	MsgForbidPeer          MessageID = "forbid_peer_not_loopback"
	MsgForbidHostPort      MessageID = "forbid_host_port_mismatch"
	MsgForbidBatchPeer     MessageID = "forbid_batch_peer_not_loopback"
	MsgForbidBatchHostPort MessageID = "forbid_batch_host_port_mismatch"
)

// MsgUpstreamNotEnabled is the row for a route whose upstream is not wired into
// this gateway process. It is kept as the last row of the table so that adding
// rows above it does not touch this line.
const MsgUpstreamNotEnabled MessageID = "upstream_not_enabled"

type messageSpec struct {
	Type    envelope.ErrorType
	Status  int
	Class   ErrorClass
	Text    string // fmt format; verbs are exactly Args %s
	Args    int
	NoRetry bool
}

// messageTable is the closed table. The ChatGPT rows
// are in this file with the rest; a row is never added anywhere else.
var messageTable = map[MessageID]messageSpec{
	MsgOllamaUnreachable: {envelope.ErrorAPI, http.StatusBadGateway, ClassUpstreamUnreach,
		"Ollama is not reachable at %s; start Ollama or set GATEWAY_OLLAMA_BASE_URL", 1, false},
	MsgOllamaTimeout: {envelope.ErrorAPI, http.StatusGatewayTimeout, ClassUpstreamTimeout,
		"Ollama at %s timed out", 1, false},
	MsgOllamaModelMissing: {envelope.ErrorNotFound, http.StatusNotFound, ClassUpstream4xx,
		"Ollama has no model %s; pull it or fix the alias", 1, true},
	MsgOllama4xx: {envelope.ErrorInvalidRequest, http.StatusBadRequest, ClassUpstream4xx,
		"Ollama rejected the request; see the gateway log", 0, true},
	MsgOllama5xx: {envelope.ErrorAPI, http.StatusBadGateway, ClassUpstream5xx,
		"Ollama upstream error; see the gateway log", 0, false},
	MsgOllamaProtocol: {envelope.ErrorAPI, http.StatusBadGateway, ClassUpstreamProtocol,
		"Ollama returned a response the gateway does not understand; see the gateway log", 0, false},
	MsgOllamaTruncated: {envelope.ErrorAPI, http.StatusBadGateway, ClassUpstreamTruncated,
		"Ollama ended the response before it was complete", 0, false},
	MsgStreamCap: {envelope.ErrorAPI, http.StatusBadGateway, ClassCapExceeded,
		"The upstream response exceeded a gateway size limit and was stopped", 0, false},

	MsgChatGPTLoginExpired: {envelope.ErrorAuthentication, http.StatusUnauthorized, ClassStoreExpired,
		"ChatGPT login expired; run the Codex CLI to refresh it, then retry", 0, true},
	MsgChatGPTLoginUnusable: {envelope.ErrorAuthentication, http.StatusUnauthorized, ClassStoreInvalid,
		"The ChatGPT login file is missing or unusable; run codex login with ChatGPT, or check cli_auth_credentials_store, then retry", 0, true},
	MsgChatGPTForbidden: {envelope.ErrorPermission, http.StatusForbidden, ClassUpstreamForbidden,
		"ChatGPT refused the request (403); see the gateway log", 0, true},
	MsgChatGPTThinkingSignature: {envelope.ErrorInvalidRequest, http.StatusBadRequest, ClassReasoningRejected,
		"capability_rejected: thinking_signature", 0, true},
	MsgChatGPTUsageLimit: {envelope.ErrorRateLimit, http.StatusTooManyRequests, ClassUpstreamUsageLimit,
		"ChatGPT plan limit reached", 0, false},
	MsgChatGPTRateLimited: {envelope.ErrorRateLimit, http.StatusTooManyRequests, ClassUpstreamRateLimit,
		"ChatGPT rate limited", 0, false},
	MsgChatGPT5xx: {envelope.ErrorAPI, http.StatusBadGateway, ClassUpstream5xx,
		"ChatGPT upstream error", 0, false},
	MsgChatGPT4xx: {envelope.ErrorInvalidRequest, http.StatusBadRequest, ClassUpstream4xx,
		"ChatGPT rejected the request; see the gateway log", 0, true},
	MsgChatGPTUnreachable: {envelope.ErrorAPI, http.StatusBadGateway, ClassUpstreamUnreach,
		"ChatGPT is not reachable", 0, false},
	MsgChatGPTTimeout: {envelope.ErrorAPI, http.StatusGatewayTimeout, ClassUpstreamTimeout,
		"ChatGPT timed out", 0, false},

	MsgUpstreamProtocol: {envelope.ErrorAPI, http.StatusBadGateway, ClassUpstreamProtocol,
		"The upstream returned a response the gateway does not understand; see the gateway log", 0, false},
	MsgUpstreamTruncated: {envelope.ErrorAPI, http.StatusBadGateway, ClassUpstreamTruncated,
		"The upstream ended the response before it was complete", 0, false},

	MsgModelNameInvalid: {envelope.ErrorInvalidRequest, http.StatusBadRequest, ClassModelNameInvalid,
		"The model name is not valid; a model name is printable ASCII of at most 128 bytes, and the valid names are listed by /v1/models", 0, true},
	MsgModelUnknown: {envelope.ErrorNotFound, http.StatusNotFound, ClassModelUnknown,
		"The model %s is not in this gateway's alias table; /v1/models lists the available names, and a native model is named <kind>/<model>, for example ollama/<model>", 1, true},
	MsgNativeOffOllama: {envelope.ErrorNotFound, http.StatusNotFound, ClassModelUnknown,
		"Native ollama model names are off; add ollama to native in the alias file to accept ollama/<model> names, or use an alias listed by /v1/models", 0, true},
	MsgNativeOffChatGPT: {envelope.ErrorNotFound, http.StatusNotFound, ClassModelUnknown,
		"Native chatgpt model names are off; adding chatgpt to native in the alias file enables them, which makes the gateway read the Codex login store at startup and exit with code 2 when there is no login, or use an alias listed by /v1/models", 0, true},
	MsgBodyTooLarge: {envelope.ErrorRequestTooLarge, http.StatusRequestEntityTooLarge, ClassClientTooLarge,
		"The request body is larger than the %s limit for this endpoint", 1, true},

	MsgPDFUnsupported: {envelope.ErrorInvalidRequest, http.StatusBadRequest, ClassCapabilityRefused,
		"PDF documents are not supported on this route; send the text as a text block", 0, true},
	MsgURLImageUnsupported: {envelope.ErrorInvalidRequest, http.StatusBadRequest, ClassCapabilityRefused,
		"Images given by URL are not supported on this route; send the image as base64", 0, true},
	MsgCitationsUnsupported: {envelope.ErrorInvalidRequest, http.StatusBadRequest, ClassCapabilityRefused,
		"Citations are not supported on this route", 0, true},
	MsgMCPUnsupported: {envelope.ErrorInvalidRequest, http.StatusBadRequest, ClassCapabilityRefused,
		"mcp_servers is not supported on this route", 0, true},
	MsgSourceUnsupported: {envelope.ErrorInvalidRequest, http.StatusBadRequest, ClassCapabilityRefused,
		"This content block source type is not supported on this route", 0, true},
	MsgImagesUnsupportedModel: {envelope.ErrorInvalidRequest, http.StatusBadRequest, ClassCapabilityRefused,
		"the selected Ollama model does not accept images", 0, true},

	MsgOllamaNotChat: {envelope.ErrorInvalidRequest, http.StatusBadRequest, ClassCapabilityRefused,
		"the selected Ollama model does not support chat; choose a model whose capabilities include completion", 0, true},
	MsgOllamaNoTools: {envelope.ErrorInvalidRequest, http.StatusBadRequest, ClassCapabilityRefused,
		"the selected Ollama model does not support tools and this request carries tools; choose a model whose capabilities include tools", 0, true},
	MsgPromptTooLong: {envelope.ErrorInvalidRequest, http.StatusBadRequest, ClassPromptTooLong,
		"capability_rejected: prompt_too_long", 0, true},

	MsgAuthMissing: {envelope.ErrorAuthentication, http.StatusUnauthorized, ClassClientAuth,
		"This request carried no credential; send a configured gateway API key in the x-api-key header or as the bearer token, or call from this machine with a bearer token of 40 or more characters.", 0, true},
	MsgAuthUnrecognized: {envelope.ErrorAuthentication, http.StatusUnauthorized, ClassClientAuth,
		"The credential was not accepted; send a configured gateway API key, or from this machine a bearer token of 40 or more characters (a short placeholder token is rejected).", 0, true},
	MsgAuthMode2Disabled: {envelope.ErrorAuthentication, http.StatusUnauthorized, ClassClientAuth,
		"Bearer-token passthrough is turned off for this gateway's current network configuration; send a configured gateway API key in the x-api-key header or as the bearer token.", 0, true},
	MsgAuthMode2Origin: {envelope.ErrorAuthentication, http.StatusUnauthorized, ClassClientAuth,
		"The request carries an Origin header, which marks it as coming from a browser page, so bearer-token passthrough is refused; send a configured gateway API key or call from a non-browser client.", 0, true},
	MsgAuthMode2ProxyHdr: {envelope.ErrorAuthentication, http.StatusUnauthorized, ClassClientAuth,
		"The request carries proxy forwarding headers (Forwarded, X-Forwarded-*, X-Real-IP, Via or a similar client-address header), so bearer-token passthrough is refused; exclude this gateway address from your proxy (for example NO_PROXY=localhost,127.0.0.1) or send a configured gateway API key.", 0, true},
	MsgAuthMode2Host: {envelope.ErrorAuthentication, http.StatusUnauthorized, ClassClientAuth,
		"The Host header is not a loopback name, so bearer-token passthrough is refused; call the gateway as localhost or 127.0.0.1 with its own port from this machine, or send a configured gateway API key.", 0, true},
	MsgForbidPeer: {envelope.ErrorPermission, http.StatusForbidden, ClassRouteForbidden,
		"This model is served from a ChatGPT login that is only available to callers on this machine, and the request did not arrive from a loopback address; call from this machine or send a configured gateway API key.", 0, true},
	MsgForbidHostPort: {envelope.ErrorPermission, http.StatusForbidden, ClassRouteForbidden,
		"This model is served from a ChatGPT login that is only available when the request's Host port is the gateway's own listening port, and a port mapping or proxy has changed it; call the gateway on its own port or send a configured gateway API key.", 0, true},
	MsgForbidBatchPeer: {envelope.ErrorPermission, http.StatusForbidden, ClassRouteForbidden,
		"This batch item uses a ChatGPT-backed model, but the batch was created by a request that did not arrive from a loopback address; create the batch from this machine or with a configured gateway API key.", 0, true},
	MsgForbidBatchHostPort: {envelope.ErrorPermission, http.StatusForbidden, ClassRouteForbidden,
		"This batch item uses a ChatGPT-backed model, but the batch was created by a request whose Host port was not the gateway's own listening port; create the batch on the gateway's own port or with a configured gateway API key.", 0, true},
	MsgUpstreamNotEnabled: {envelope.ErrorAPI, http.StatusServiceUnavailable, ClassUpstreamUnreach,
		"The upstream that serves this model is not enabled in this gateway process; check the gateway startup log and the alias file.", 0, true},
}

// NewError builds the *Error for a closed-table row. args fill the row's %s
// verbs and must be gateway-validated values. A wrong id or argument count is a
// programmer error and yields an internal-class error with a fixed message rather
// than a panic, so a bug can never leak a Go string to a client.
func NewError(id MessageID, args ...string) *Error {
	spec, ok := messageTable[id]
	if !ok || len(args) != spec.Args {
		return &Error{
			Type: envelope.ErrorAPI, Status: http.StatusInternalServerError, Class: ClassInternal,
			Msg: "internal error", id: id,
		}
	}
	vals := make([]any, len(args))
	for i, a := range args {
		vals[i] = a
	}
	msg := spec.Text
	if spec.Args > 0 {
		msg = fmt.Sprintf(spec.Text, vals...)
	}
	return &Error{
		Type: spec.Type, Status: spec.Status, Class: spec.Class, Msg: msg,
		NoRetry: spec.NoRetry, id: id,
	}
}

// MessageRow is a read-only view of one table row, for completeness tests and
// docs generation.
type MessageRow struct {
	ID      MessageID
	Type    envelope.ErrorType
	Status  int
	Class   ErrorClass
	Text    string
	Args    int
	NoRetry bool
}

// MessageRows returns every row of the closed table sorted by id.
func MessageRows() []MessageRow {
	out := make([]MessageRow, 0, len(messageTable))
	for id, s := range messageTable {
		out = append(out, MessageRow{id, s.Type, s.Status, s.Class, s.Text, s.Args, s.NoRetry})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}
