package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/prompted-labs/prompted-gateway/internal/auth"
	"github.com/prompted-labs/prompted-gateway/internal/observability"
	"github.com/prompted-labs/prompted-gateway/internal/upstream"
	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt"
)

// newChatGPT is the credential step: it builds the ChatGPT
// adapter, which reads and checks the login store. A failure is the exit 2
// refusal with a fixed fix text, or exit 3 when the location variable is the
// problem; the gateway never falls back to Ollama-only.
func newChatGPT(ctx context.Context, logger *slog.Logger) (*chatgpt.Adapter, *startupRefusal) {
	ad, err := chatgpt.New(ctx, chatgpt.Config{Version: version, Logger: logger})
	if err == nil {
		return ad, nil
	}
	var se *chatgpt.StartupError
	if !errors.As(err, &se) {
		return nil, &startupRefusal{
			reason: reasonChatGPTStore, exitCode: exitCredentialFailure, env: envCodexStore,
			fix: "the ChatGPT login store could not be used; see the gateway documentation",
		}
	}
	if se.Kind == chatgpt.StartupEnv {
		return nil, envRefusal(se.EnvVar(), se.Fix())
	}
	return nil, &startupRefusal{
		reason: reasonChatGPTStore, exitCode: exitCredentialFailure, env: envCodexStore, fix: se.Fix(),
	}
}

// authorizeRoute is the route authorization stage:
// it runs after Resolve and before Open, once per request and once per batch
// item. It is the one place the command package knows a route's kind: a ChatGPT
// route spends the operator's own login, so it is served only to a Mode 1 caller,
// or a Mode 2 caller whose peer is loopback and whose Host port is the listener's
// port. Everything else is a 403 with a forbid_reason and zero upstream calls.
//
// A batch item has no connection of its own, so it is held to the decision made
// for the request that created its batch: the stored value is read
// from the item's context, and an item with none is refused.
func authorizeRoute(r *http.Request, route upstream.Route) *upstream.Error {
	if route.Kind != upstream.KindChatGPT {
		return nil
	}
	ctx := r.Context()
	var access auth.RouteAccess
	batchID, _ := observability.BatchFrom(ctx)
	inBatch := batchID != ""
	if inBatch {
		stored, ok := auth.RouteAccessFromContext(ctx)
		if !ok {
			stored = auth.RouteAccess{Reason: auth.ForbidPeerNotLoopback}
		}
		access = stored
	} else {
		access = auth.DecideRouteAccess(r)
	}
	if access.Allowed {
		return nil
	}
	observability.AccumulatorFrom(ctx).SetForbidReason(string(access.Reason))
	switch {
	case inBatch && access.Reason == auth.ForbidHostPortMismatch:
		return upstream.NewError(upstream.MsgForbidBatchHostPort)
	case inBatch:
		return upstream.NewError(upstream.MsgForbidBatchPeer)
	case access.Reason == auth.ForbidHostPortMismatch:
		return upstream.NewError(upstream.MsgForbidHostPort)
	}
	return upstream.NewError(upstream.MsgForbidPeer)
}
