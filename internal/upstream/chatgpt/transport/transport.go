package transport

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptrace"

	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/internal/codexstore"
)

// Transport sends authorized requests to the pinned Responses endpoint. It is
// safe for concurrent use; each Open is independent.
type Transport struct {
	cfg    Config
	store  *codexstore.Store
	client *http.Client
	ua     string
}

// New validates cfg and builds a Transport. It makes no network call and reads
// nothing: the login store was opened (and checked) by the caller.
func New(cfg Config) (*Transport, error) {
	cfg, err := cfg.withDefaults()
	if err != nil {
		return nil, err
	}
	var rt http.RoundTripper = newBaseTransport(cfg.ConnectTimeout)
	if cfg.TestRoundTripper != nil {
		rt = cfg.TestRoundTripper
	}
	return &Transport{
		cfg:    cfg,
		store:  cfg.Store,
		client: newHTTPClient(rt),
		ua:     "prompted-gateway/" + cfg.Version,
	}, nil
}

// UserAgent returns the User-Agent value every request carries.
func (t *Transport) UserAgent() string { return t.ua }

// Open POSTs body (the JSON request, built by the caller) to the Responses
// endpoint and returns the response as a Stream once the status line and headers
// show a 200 event stream, or a 200 that declares no media type and whose first
// line is an event-stream line (a candidate stream).
//
// The order is fixed. The credential check runs first (codexstore.Store.Do): an
// expired store is the expired-store error with no request built and none sent.
// Each attempt builds a fresh request, from scratch, and the authorizer pins and
// credentials it. A 401 is consumed by the store's re-read rule and never
// returned.
//
// Failures, all before any stream:
//   - a codexstore error (*codexstore.StoreError, codexstore.ErrHostNotPinned),
//     unchanged: errors.Is(err, codexstore.ErrStoreExpired) is the expired-store case;
//   - *Error: unreachable (connect, DNS, TLS, connect timeout), timeout (first
//     event, idle, total), protocol (a 3xx, a non-event-stream 200, any other
//     status, or a 200 with no declared media type whose first line is not an
//     event-stream line), cap, truncated;
//   - *StatusError for a 4xx or 5xx, with only the bounded structured fields;
//   - the caller's own context error when the caller cancelled.
//
// Open never reads ahead of the status line and headers, with one exception: a
// 200 that declares no media type is read up to the first line's prefix (at most
// candidateWindow bytes, through the stream's own buffered reader, so the bytes
// go back to the parser and are kept nowhere). Past that it returns the Stream
// and leaves the first-event timer running until the caller reads a non-prelude
// event.
func (t *Transport) Open(ctx context.Context, body []byte) (*Stream, error) {
	rctx, cancel := context.WithCancelCause(ctx)
	c := &call{parent: ctx, ctx: rctx, cancel: cancel}
	c.wd = startWatchdog(rctx, t.cfg.Clock, t.cfg.FirstEventTimeout, t.cfg.IdleTimeout, t.cfg.TotalTimeout, cancel)

	// The first-event timer starts once a request body has been written.
	trace := &httptrace.ClientTrace{WroteRequest: func(httptrace.WroteRequestInfo) { c.wd.armFirst() }}
	tctx := httptrace.WithClientTrace(rctx, trace)

	build := func() (*http.Request, error) { return t.newRequest(tctx, body) }
	send := func(req *http.Request) (*http.Response, error) {
		resp, err := t.client.Do(req)
		if err != nil {
			return nil, c.classifyDo()
		}
		return resp, nil
	}

	resp, err := t.store.Do(rctx, build, send)
	if err != nil {
		e := err
		if ce, ok := c.cancelled(); ok && !isTyped(err) {
			e = ce // a timer or the caller's cancellation, however the failure surfaced
		}
		c.release()
		return nil, e
	}
	c.wd.ensureFirst() // fallback for a connection layer that never fires the trace

	// The response header names are read once, here, for a refusal and for a stream.
	names := responseHeaderNames(resp.Header)
	candidate, e := t.statusError(c, resp, names)
	if e != nil {
		_ = resp.Body.Close()
		c.release()
		return nil, e
	}
	mb := &meteredBody{rc: resp.Body, wd: c.wd, max: t.cfg.MaxStreamBytes}
	st := newStream(mb, c, resp.StatusCode, t.cfg.MaxLineBytes, t.cfg.MaxEventBytes)
	st.names = names
	if candidate {
		// A 200 with no declared media type is a stream only if its first line says
		// so. Anything else is the one protocol refusal, carrying the response's
		// status, media class and header names; a timer or the caller's own
		// cancellation during the examination is reported as itself.
		if err := st.checkFirstLine(); err != nil {
			if errors.Is(err, errNotStream) {
				err = newProtocolError(st.status, MediaNone, names)
			}
			st.release()
			return nil, err
		}
	}
	return st, nil
}

// isTyped reports whether err is one of this package's own typed failures or a
// store error, which are returned as they are.
func isTyped(err error) bool {
	var te *Error
	var se *codexstore.StoreError
	return errors.As(err, &te) || errors.As(err, &se) || errors.Is(err, codexstore.ErrHostNotPinned)
}

// newRequest builds one attempt's request from scratch. The header set is the
// allowlist: Content-Type, Accept, User-Agent. The authorizer adds the
// credential headers; nothing else is ever set.
func (t *Transport) newRequest(ctx context.Context, body []byte) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, responsesURL, bytes.NewReader(body))
	if err != nil {
		return nil, newError(KindInternal)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("User-Agent", t.ua)
	return req, nil
}

// statusError maps the response status and content type. Its first result says
// whether the response is a candidate stream: status exactly 200 and media class
// exactly none, the class the mapper returns for an absent or blank Content-Type
// (see candidateWindow). A declared type, malformed or not, and every other
// status is a protocol refusal; a declared type is never overridden. It returns
// a nil error for a declared event stream and for a candidate. An error body is
// read only for a 4xx or 5xx, bounded, and only its structured fields are kept.
// A protocol refusal (a 3xx, another 2xx, a 1xx, or a 200 that is not an event
// stream) reads no body byte: the caller only closes it. The refusal keeps the
// status, the media class and the header names and nothing else.
func (t *Transport) statusError(c *call, resp *http.Response, names []string) (bool, error) {
	sc := resp.StatusCode
	switch {
	case sc >= 400 && sc < 600:
		b, _ := io.ReadAll(io.LimitReader(resp.Body, errorBodyLimit))
		if ce, ok := c.cancelled(); ok {
			return false, ce // a timer fired, or the caller left, while the body was read
		}
		return false, parseStatusError(sc, b, resp.Header.Get("Retry-After"))
	case sc != http.StatusOK:
		// 3xx (a refused redirect), 1xx or another 2xx: not a stream.
		return false, newProtocolError(sc, mediaClass(resp.Header.Get("Content-Type")), names)
	}
	m := mediaClass(resp.Header.Get("Content-Type"))
	switch {
	case m == MediaSSE:
		return false, nil
	case sc == http.StatusOK && m == MediaNone:
		return true, nil
	}
	return false, newProtocolError(sc, m, names)
}
