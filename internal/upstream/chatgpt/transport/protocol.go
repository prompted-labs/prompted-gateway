package transport

import (
	"mime"
	"strings"
)

// Media is the closed media class of a refused response's Content-Type. Its only
// values are the seven constants below; the raw header value, the parsed type and
// every parameter are never kept.
type Media string

// The media classes. The set is closed: adding a word is a deliberate change.
const (
	MediaSSE       Media = "event_stream" // text/event-stream
	MediaJSON      Media = "json"         // application/json, or any subtype ending +json
	MediaHTML      Media = "html"         // text/html, application/xhtml+xml
	MediaText      Media = "text"         // any other text/*
	MediaOther     Media = "other"        // parsed, none of the above
	MediaNone      Media = "none"         // absent, or empty after trimming
	MediaMalformed Media = "malformed"    // present, non-empty, and refused by the parser
)

// mediaClass maps a Content-Type value to its class. It is the only function that
// reads that value, every return is a constant, and matching is on the lower-cased
// type and subtype only (the parser lower-cases them): parameters are never looked
// at. A source gate pins this shape.
func mediaClass(v string) Media {
	if strings.TrimSpace(v) == "" {
		return MediaNone
	}
	mt, _, err := mime.ParseMediaType(v)
	if err != nil {
		return MediaMalformed
	}
	switch {
	case mt == "text/event-stream":
		return MediaSSE
	case mt == "application/json" || strings.HasSuffix(mt, "+json"):
		return MediaJSON
	case mt == "text/html" || mt == "application/xhtml+xml":
		return MediaHTML
	case strings.HasPrefix(mt, "text/"):
		return MediaText
	}
	return MediaOther
}

// newProtocolError builds the one protocol refusal: a response whose status or
// content type the transport does not accept. The status is kept only when it is a
// real HTTP status (100 to 599), else 0. names is already bounded by
// responseHeaderNames and is copied. It is called only from statusError and from
// the one place in Open that turns the first-line check's refusal into this
// error.
func newProtocolError(status int, media Media, names []string) *Error {
	if status < 100 || status > 599 {
		status = 0
	}
	return &Error{kind: KindProtocol, status: status, media: media, names: append([]string(nil), names...)}
}
