package tracer

import (
	"context"
	"net/http"

	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/internal/codexstore"
	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/transport"
)

// transportSeam is the test seam: nil in production, assigned
// only from export_test.go. NewTransport is its one reader.
var transportSeam http.RoundTripper

// OpenStore opens the login store the production way: the location
// rule, the descriptor checks and the expiry rule of codexstore, nothing of this
// package's own. A live run calls it once and hands the store to NewTransport.
func OpenStore(ctx context.Context) (*codexstore.Store, error) {
	return codexstore.Open(ctx)
}

// NewTransport builds the tracer's transport: the production constructor over the
// given store, whose authorizer is the production one. version is the gateway
// version of the honest user agent.
func NewTransport(store *codexstore.Store, version string) (*transport.Transport, error) {
	return transport.New(transport.Config{Store: store, Version: version, TestRoundTripper: transportSeam})
}
