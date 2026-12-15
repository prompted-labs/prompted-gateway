package auth

import "net/http"

// RejectReason is the closed enum behind the `auth_reject_reason` log field and
// the 401 message table. The
// empty value means the request was accepted.
type RejectReason string

// The rejection reasons. Order matches the Mode 2 evaluation order.
const (
	ReasonNone             RejectReason = ""
	ReasonMissing          RejectReason = "missing"
	ReasonUnrecognized     RejectReason = "unrecognized"
	ReasonMode2Disabled    RejectReason = "mode2_disabled"
	ReasonMode2Origin      RejectReason = "mode2_origin"
	ReasonMode2ProxyHeader RejectReason = "mode2_proxy_header"
	ReasonMode2Host        RejectReason = "mode2_host"
)

// ForbidReason is the closed enum behind the `forbid_reason` log field and the
// 403 message table. The ChatGPT route authorization produces it; the table
// lives here so every client-visible sentence
// of the auth surface is in one reviewed place.
type ForbidReason string

// The two 403 reasons.
const (
	ForbidPeerNotLoopback  ForbidReason = "peer_not_loopback"
	ForbidHostPortMismatch ForbidReason = "host_port_mismatch"
)

// Error classes the auth surface reports (`error_class` log field).
const (
	ErrorClassClientAuth     = "client_auth"
	ErrorClassRouteForbidden = "route_forbidden"
)

// HeaderShouldRetry is the response header that tells Anthropic-SDK-based
// clients not to retry. Every 401 and 403 of this surface carries it with the
// value NoRetryValue (a 401 without it was retried seven times).
const (
	HeaderShouldRetry = "x-should-retry"
	NoRetryValue      = "false"
)

// SetNoRetry marks a response as not retryable by the client.
func SetNoRetry(h http.Header) { h.Set(HeaderShouldRetry, NoRetryValue) }

// rejectMessages is the closed 401 sentence table. Each message is one ASCII
// sentence of fixed text: no interpolation and no echo of any request value.
// The phrase "bearer-token passthrough" is the one
// client-text term for Mode 2.
var rejectMessages = map[RejectReason]string{
	ReasonMissing:          "This request carried no credential; send a configured gateway API key in the x-api-key header or as the bearer token, or call from this machine with a bearer token of 40 or more characters.",
	ReasonUnrecognized:     "The credential was not accepted; send a configured gateway API key, or from this machine a bearer token of 40 or more characters (a short placeholder token is rejected).",
	ReasonMode2Disabled:    "Bearer-token passthrough is turned off for this gateway's current network configuration; send a configured gateway API key in the x-api-key header or as the bearer token.",
	ReasonMode2Origin:      "The request carries an Origin header, which marks it as coming from a browser page, so bearer-token passthrough is refused; send a configured gateway API key or call from a non-browser client.",
	ReasonMode2ProxyHeader: "The request carries proxy forwarding headers (Forwarded, X-Forwarded-*, X-Real-IP, Via or a similar client-address header), so bearer-token passthrough is refused; exclude this gateway address from your proxy (for example NO_PROXY=localhost,127.0.0.1) or send a configured gateway API key.",
	ReasonMode2Host:        "The Host header is not a loopback name, so bearer-token passthrough is refused; call the gateway as localhost or 127.0.0.1 with its own port from this machine, or send a configured gateway API key.",
}

// forbidMessages is the closed 403 sentence table for a request served from the
// front door.
var forbidMessages = map[ForbidReason]string{
	ForbidPeerNotLoopback:  "This model is served from a ChatGPT login that is only available to callers on this machine, and the request did not arrive from a loopback address; call from this machine or send a configured gateway API key.",
	ForbidHostPortMismatch: "This model is served from a ChatGPT login that is only available when the request's Host port is the gateway's own listening port, and a port mapping or proxy has changed it; call the gateway on its own port or send a configured gateway API key.",
}

// forbidBatchItemMessages is the 403 sentence table for a batch item whose
// creating request failed the ChatGPT route authorization.
var forbidBatchItemMessages = map[ForbidReason]string{
	ForbidPeerNotLoopback:  "This batch item uses a ChatGPT-backed model, but the batch was created by a request that did not arrive from a loopback address; create the batch from this machine or with a configured gateway API key.",
	ForbidHostPortMismatch: "This batch item uses a ChatGPT-backed model, but the batch was created by a request whose Host port was not the gateway's own listening port; create the batch on the gateway's own port or with a configured gateway API key.",
}

// RejectReasons lists every rejection reason in evaluation order.
func RejectReasons() []RejectReason {
	return []RejectReason{ReasonMissing, ReasonUnrecognized, ReasonMode2Disabled,
		ReasonMode2Origin, ReasonMode2ProxyHeader, ReasonMode2Host}
}

// ForbidReasons lists every 403 reason.
func ForbidReasons() []ForbidReason {
	return []ForbidReason{ForbidPeerNotLoopback, ForbidHostPortMismatch}
}

// Message returns the fixed client-visible sentence for the reason. An unknown
// reason yields the "unrecognized" sentence, so a message is never empty.
func (r RejectReason) Message() string {
	if m, ok := rejectMessages[r]; ok {
		return m
	}
	return rejectMessages[ReasonUnrecognized]
}

// Message returns the fixed 403 sentence for a request-time refusal.
func (f ForbidReason) Message() string { return forbidMessages[f] }

// BatchItemMessage returns the fixed 403 sentence for a batch item refusal.
func (f ForbidReason) BatchItemMessage() string { return forbidBatchItemMessages[f] }
