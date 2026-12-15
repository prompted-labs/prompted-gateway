package transport

import (
	"net"
	"net/http"
	"time"
)

// newBaseTransport builds the connection layer: no proxy (the proxy environment
// is ignored, so the bearer is never routed through one), TLS from the system
// roots, compression off (so no header outside the allowlist is added), and one
// connection per call (keep-alive off, so closing a body ends the connection
// and nothing idles). The proxy field is set explicitly to nil rather than left
// to the zero value, so the intent is visible and the source gate can require
// it.
func newBaseTransport(connect time.Duration) *http.Transport {
	return &http.Transport{
		Proxy:                  nil,
		DialContext:            (&net.Dialer{Timeout: connect}).DialContext,
		TLSHandshakeTimeout:    connect,
		DisableCompression:     true,
		DisableKeepAlives:      true,
		MaxResponseHeaderBytes: 64 << 10,
	}
}

// newHTTPClient wraps rt in the transport's client. Redirects are refused: the
// 3xx comes back as a response, is mapped to a protocol error, and is never
// followed.
func newHTTPClient(rt http.RoundTripper) *http.Client {
	return &http.Client{
		Transport: rt,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}
