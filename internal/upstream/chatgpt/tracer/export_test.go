package tracer

import "net/http"

// SetTransportSeam is the one writer of the transport test seam: only this test-only file assigns it.
func SetTransportSeam(rt http.RoundTripper) { transportSeam = rt }

// TransportSeamIsNil reports whether the seam is unset, as it is in production.
func TransportSeamIsNil() bool { return transportSeam == nil }
