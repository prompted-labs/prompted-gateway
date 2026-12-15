package chatgpt

import "net/http"

// transportSeam is the test seam. It is a package-level variable
// with no initializer, so production code sees nil and the transport
// builds its own pinned connection layer. A test assigns it from export_test.go
// to aim the production transport, authorizer included, at a loopback stub. The
// source gate RunTransportSeamGate allows exactly one non-test use: the value of
// the TestRoundTripper key in the transport.Config literal in adapter.go.
var transportSeam http.RoundTripper
