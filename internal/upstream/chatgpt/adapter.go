package chatgpt

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"sync/atomic"

	"github.com/prompted-labs/prompted-gateway/internal/observability"
	"github.com/prompted-labs/prompted-gateway/internal/stream"
	"github.com/prompted-labs/prompted-gateway/internal/upstream"
	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/apierr"
	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/decode"
	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/internal/codexstore"
	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/translate"
	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/transport"
)

// Config configures an Adapter.
type Config struct {
	// Version is the gateway version for User-Agent: prompted-gateway/<version>.
	// Empty means "dev".
	Version string
	// Logger receives the store's account-changed WARN (a boolean, never an id)
	// and the unknown-effort WARN (the client's effort word, bounded). cmd passes
	// the redacting logger. Nil logs nothing.
	Logger *slog.Logger
}

// Adapter is the ChatGPT upstream.Upstream. It is safe for concurrent use.
type Adapter struct {
	store *codexstore.Store
	tr    *transport.Transport
	log   *slog.Logger
	// replay turns on replay of sealed reasoning items. It is false in every
	// production adapter: the live tracer did not observe the service accepting a
	// replayed reasoning item, so until that is observed a history's thinking
	// blocks are dropped (the capability table says so). Only a test file assigns
	// it.
	replay bool
}

var _ upstream.Upstream = (*Adapter)(nil)

// New reads and checks the login store and builds the adapter. It
// makes no network call. A failure is a *StartupError; the command package maps
// it to exit 3 (the store location variable) or exit 2 (the store), and never
// falls back to another upstream.
//
// The store location is resolved by the one rule in the store package. A
// relative home directory is refused before the store package resolves anything
// (a security rule): with no location variable set, a relative HOME would
// otherwise make the store path depend on the working directory.
func New(ctx context.Context, cfg Config) (*Adapter, error) {
	if err := requireAbsoluteHome(); err != nil {
		return nil, err
	}
	var opts []codexstore.Option
	if cfg.Logger != nil {
		opts = append(opts, codexstore.WithLogger(cfg.Logger))
	}
	st, err := codexstore.Open(ctx, opts...)
	if err != nil {
		return nil, startupError(err)
	}
	tr, err := transport.New(transport.Config{
		Store:            st,
		Version:          cfg.Version,
		TestRoundTripper: transportSeam,
	})
	if err != nil {
		return nil, &StartupError{Kind: StartupStore, Reason: ReasonInternal}
	}
	return &Adapter{store: st, tr: tr, log: cfg.Logger}, nil
}

// requireAbsoluteHome refuses a set but relative home directory. An unset HOME is
// left to the store package, which reports the store as missing unless the
// location variable names it.
func requireAbsoluteHome() error {
	home, err := os.UserHomeDir()
	if err != nil || filepath.IsAbs(home) {
		return nil
	}
	return &StartupError{Kind: StartupStore, Reason: ReasonHomeNotAbsolute}
}

// Kind implements upstream.Upstream.
func (a *Adapter) Kind() upstream.Kind { return upstream.KindChatGPT }

// StorePath is the login store's location, for the startup inventory
// (`codex_store`). It is a location, not a credential.
func (a *Adapter) StorePath() string { return a.store.Path() }

// errNotSent is the sentinel the credential check's build callback returns: the
// check wants the store's own pre-request rule (expiry with skew, the proactive
// re-read) and nothing else, so no request is built or sent.
var errNotSent = errors.New("chatgpt: no request is sent")

// Open implements upstream.Upstream. The order is fixed: the
// credential check runs first, before any request is built or sent, so an
// expired store is the expired-store error with no upstream request;
// then the translator, whose refusals are typed and also send nothing; then the
// transport; then the decoder over the reply.
//
// Attempt accounting: every failure raised before an inference
// request was handed to a round trip is marked not sent, so the server records
// zero attempts and no upstream call. A round trip is noted from the connection
// layer's own hook (one note per request the HTTP client starts, so the store's
// 401 re-read counts twice), and from the test round tripper's wrapper.
//
// The reply is read ahead until the first substantive event: a failure
// event in front of any output is an error of Open, never a half-started stream.
func (a *Adapter) Open(ctx context.Context, req *upstream.Request) (stream.Source, error) {
	if req == nil {
		return nil, upstream.MarkNotSent(apierr.InternalError())
	}
	// The credential check: the store's own pre-request rule, no request built.
	if _, err := a.store.Do(ctx,
		func() (*http.Request, error) { return nil, errNotSent },
		func(*http.Request) (*http.Response, error) { return nil, errNotSent }); err != nil && !errors.Is(err, errNotSent) {
		return nil, upstream.MarkNotSent(a.mapFailure(ctx, err, apierr.Replay{}))
	}
	if ctx.Err() != nil {
		return nil, upstream.MarkNotSent(ctx.Err())
	}
	res, err := translate.Build(req, translate.Options{Model: req.Route.Model, ReplayReasoning: a.replay})
	if err != nil {
		return nil, upstream.MarkNotSent(err)
	}

	a.warnUnknownEffort(ctx, res.UnknownEffort)

	rctx, sink := upstream.WithAttempts(ctx)
	rctx = withAttemptTrace(rctx)
	st, err := a.tr.Open(rctx, res.Body)
	if err != nil {
		return nil, a.sent(sink, a.mapFailure(ctx, err, apierr.Replay{ReasoningInputs: res.ReasoningInputs}))
	}
	dec := decode.New(&rawSource{st: st}, decode.Options{
		Model:        req.Route.Model,
		EmitThinking: req.Thinking.Enabled(),
	})
	var buffered []stream.Event
	for {
		ev, nerr := dec.Next()
		if nerr != nil {
			_ = dec.Close()
			return nil, a.sent(sink, nerr)
		}
		buffered = append(buffered, ev)
		if ev.Substantive() {
			break
		}
	}
	return stream.Prefixed(buffered, dec), nil
}

// warnUnknownEffort writes one warn_unknown_effort record when the client's
// effort word was not one the translator knows and the request carries medium
// instead. The word is client text: it is already limited to 1-16 lowercase
// letters when parsed, and it is bounded again here. The request id is stamped
// by the redacting handler from ctx.
func (a *Adapter) warnUnknownEffort(ctx context.Context, word string) {
	if word == "" || a.log == nil {
		return
	}
	a.log.LogAttrs(ctx, slog.LevelWarn, observability.EventWarnUnknownEffort,
		slog.String("event", observability.EventWarnUnknownEffort),
		slog.Int("log_schema", observability.LogSchema),
		slog.String("requested_effort", observability.SanitizeClientWord(word)),
		slog.String("effort_sent", "medium"),
	)
}

// withAttemptTrace makes the HTTP client note one attempt each time it starts a
// request (it asks for a connection once per client.Do, so the store's 401 re-read
// counts twice and a redirect hop counts too). The transport's own trace composes
// with this one.
func withAttemptTrace(ctx context.Context) context.Context {
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GetConn: func(string) { upstream.NoteAttempt(ctx) },
	})
}

// sent marks err not sent when no round trip was noted for this call.
func (a *Adapter) sent(sink *upstream.Attempts, err error) error {
	if sink.Count() == 0 {
		return upstream.MarkNotSent(err)
	}
	return err
}

// mapFailure turns a credential-check or transport failure into the typed error
// the server writes. Only fixed table rows come out: no upstream text, store
// value, URL or path reaches a client. A caller that left is told so by its own
// context.
func (a *Adapter) mapFailure(ctx context.Context, err error, r apierr.Replay) error {
	var se *transport.StatusError
	var te *transport.Error
	switch {
	case errors.Is(err, codexstore.ErrStoreExpired):
		return apierr.LoginExpired()
	case errors.Is(err, codexstore.ErrStoreInvalid):
		return apierr.LoginUnusable()
	case ctx.Err() != nil:
		return ctx.Err()
	case errors.As(err, &se):
		return apierr.FromStatus(apierr.HTTPStatus{Status: se.Status, Code: se.Code, Type: se.Type,
			Param: se.Param, RetryAfterSeconds: se.RetryAfterSeconds}, r)
	case errors.As(err, &te):
		return apierr.FromKind(kindOf(te.Kind()))
	}
	return apierr.InternalError()
}

// kindOf maps a transport failure kind onto the error table's kind.
func kindOf(k transport.Kind) apierr.Kind {
	switch k {
	case transport.KindUnreachable:
		return apierr.Unreachable
	case transport.KindTimeout:
		return apierr.Timeout
	case transport.KindTruncated:
		return apierr.Truncated
	case transport.KindCap:
		return apierr.Cap
	case transport.KindProtocol:
		return apierr.Protocol
	}
	return apierr.Internal
}

// rawSource adapts the transport's event stream to the decoder's input and maps
// its failures onto the error table, so the decoder never sees a transport type.
//
// The transport's stream releases its connection itself when Next fails or ends,
// and its release is not idempotent, so once Next has reported either, Close is a
// no-op: the connection is closed exactly once.
type rawSource struct {
	st   *transport.Stream
	done atomic.Bool
}

func (r *rawSource) Next() (decode.Event, error) {
	ev, err := r.st.Next()
	if err != nil {
		r.done.Store(true)
		if errors.Is(err, io.EOF) {
			return decode.Event{}, io.EOF
		}
		var te *transport.Error
		if errors.As(err, &te) {
			return decode.Event{}, apierr.FromKind(kindOf(te.Kind()))
		}
		return decode.Event{}, err
	}
	return decode.Event{Name: ev.Name, Data: ev.Data}, nil
}

func (r *rawSource) Close() error {
	if r.done.Load() {
		return nil
	}
	return r.st.Close()
}
