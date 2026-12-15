package ollama

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/prompted-labs/prompted-gateway/internal/stream"
	"github.com/prompted-labs/prompted-gateway/internal/upstream"
)

// Timeout and size defaults. The connect timeout is real time (the
// dialer's); the other three run on the injected stream.Clock.
const (
	defaultConnectTimeout    = 5 * time.Second
	defaultFirstEventTimeout = 300 * time.Second
	defaultIdleTimeout       = 120 * time.Second
	defaultTotalTimeout      = 30 * time.Minute

	defaultMaxLineBytes   = 1 << 20   // SSE line: 1 MiB
	defaultMaxEventBytes  = 4 << 20   // SSE event: 4 MiB
	defaultMaxStreamBytes = 256 << 20 // total upstream stream bytes: 256 MiB
)

// anthropicVersion is the constant version header. It is never taken from the
// client; the daemon does not need it but it is harmless.
const anthropicVersion = "2023-06-01"

// newHTTPClient builds the adapter's own client: no proxy (the proxy
// environment is ignored), redirects refused (the 3xx comes back as a response
// and is mapped to a protocol error, never followed), compression off (so no
// header outside the static allowlist is added), and one connection per call
// (keep-alive off, so closing a body ends the connection and nothing idles).
func newHTTPClient(connect time.Duration) *http.Client {
	tr := &http.Transport{
		Proxy:                  nil,
		DialContext:            (&net.Dialer{Timeout: connect}).DialContext,
		TLSHandshakeTimeout:    connect,
		DisableCompression:     true,
		DisableKeepAlives:      true,
		MaxResponseHeaderBytes: 64 << 10,
	}
	return &http.Client{
		Transport: tr,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// Sentinel causes. They are internal: classification turns each into a closed
// table error, so none of their text reaches a client.
var (
	errFirstEventTimeout = errors.New("ollama: first event timer fired")
	errIdleTimeout       = errors.New("ollama: idle timer fired")
	errTotalTimeout      = errors.New("ollama: total timer fired")
	errReleased          = errors.New("ollama: call released")
	errClosed            = errors.New("ollama: source closed")
	errStreamCap         = errors.New("ollama: stream byte cap")
	errLineCap           = errors.New("ollama: line cap")
	errEventCap          = errors.New("ollama: event cap")
)

func isTimeoutCause(err error) bool {
	return errors.Is(err, errFirstEventTimeout) || errors.Is(err, errIdleTimeout) || errors.Is(err, errTotalTimeout)
}

func isCapErr(err error) bool {
	return errors.Is(err, errStreamCap) || errors.Is(err, errLineCap) || errors.Is(err, errEventCap)
}

type wdCmd int

const (
	cmdArmFirst wdCmd = iota
	cmdStopFirst
	cmdByte
)

// watchdog owns the three timers for one upstream call. One goroutine owns
// every timer, so there is no timer lock; the reader talks to it through cmds.
//
//   - FIRST-EVENT (300 s): armed when the request body has been written, stopped
//     at the first upstream SSE event whose own name is not in the prelude set
//     {message_start, ping}.
//   - IDLE (120 s): runs on raw body bytes. It does not exist before the first
//     body byte and is reset on every read that returns bytes (pings and
//     non-substantive events included).
//   - TOTAL (30 min): armed at start.
//
// A fire cancels the request context with a sentinel cause; the blocked read or
// Do returns and classification maps the cause to the closed table.
type watchdog struct {
	clock                 stream.Clock
	firstD, idleD, totalD time.Duration
	cancel                context.CancelCauseFunc
	reqCtx                context.Context

	cmds     chan wdCmd
	quit     chan struct{}
	done     chan struct{}
	quitOnce sync.Once
}

func startWatchdog(reqCtx context.Context, clock stream.Clock, first, idle, total time.Duration, cancel context.CancelCauseFunc) *watchdog {
	w := &watchdog{
		clock: clock, firstD: first, idleD: idle, totalD: total,
		cancel: cancel, reqCtx: reqCtx,
		cmds: make(chan wdCmd), quit: make(chan struct{}), done: make(chan struct{}),
	}
	go w.run()
	return w
}

func (w *watchdog) run() {
	defer close(w.done)
	totalT := w.clock.NewTimer(w.totalD)
	defer totalT.Stop()
	var firstT, idleT stream.Timer
	var firstC, idleC <-chan time.Time
	firstStopped := false
	defer func() {
		if firstT != nil {
			firstT.Stop()
		}
		if idleT != nil {
			idleT.Stop()
		}
	}()
	for {
		select {
		case <-w.quit:
			return
		case <-w.reqCtx.Done():
			return
		case c := <-w.cmds:
			switch c {
			case cmdArmFirst:
				if firstT == nil && !firstStopped {
					firstT = w.clock.NewTimer(w.firstD)
					firstC = firstT.C()
				}
			case cmdStopFirst:
				firstStopped = true
				if firstT != nil {
					firstT.Stop()
					firstT, firstC = nil, nil
				}
			case cmdByte:
				if idleT == nil {
					idleT = w.clock.NewTimer(w.idleD)
					idleC = idleT.C()
				} else {
					idleT.Reset(w.idleD)
				}
			}
		case <-firstC:
			w.cancel(errFirstEventTimeout)
			return
		case <-idleC:
			w.cancel(errIdleTimeout)
			return
		case <-totalT.C():
			w.cancel(errTotalTimeout)
			return
		}
	}
}

func (w *watchdog) send(c wdCmd) {
	if w == nil {
		return
	}
	select {
	case w.cmds <- c:
	case <-w.done:
	}
}

func (w *watchdog) armFirst()  { w.send(cmdArmFirst) }
func (w *watchdog) stopFirst() { w.send(cmdStopFirst) }
func (w *watchdog) touch()     { w.send(cmdByte) }

// stop ends the goroutine and waits for it, so a released call leaves nothing
// running.
func (w *watchdog) stop() {
	if w == nil {
		return
	}
	w.quitOnce.Do(func() { close(w.quit) })
	<-w.done
}

// call is the lifetime of one upstream call: its cancellable context, its
// watchdog and the error classification that turns a transport or read failure
// into a closed-table error.
type call struct {
	parent   context.Context
	ctx      context.Context
	cancel   context.CancelCauseFunc
	wd       *watchdog
	hostPort string
	once     sync.Once
}

// release stops the watchdog and cancels the request. Idempotent. Classify
// BEFORE releasing: the first cancel cause wins.
func (c *call) release() {
	c.once.Do(func() {
		c.wd.stop()
		c.cancel(errReleased)
	})
}

// cancelled maps a cancellation to its error: a watchdog timer to the timeout
// row, the client's own cancellation to the parent context's error, an
// adapter-side release to errClosed.
func (c *call) cancelled() (error, bool) {
	cause := context.Cause(c.ctx)
	if isTimeoutCause(cause) {
		return upstream.NewError(upstream.MsgOllamaTimeout, c.hostPort), true
	}
	if pe := c.parent.Err(); pe != nil {
		return pe, true
	}
	if errors.Is(cause, errReleased) {
		return errClosed, true
	}
	return nil, false
}

// classifyDo maps an http.Client.Do failure (before any response).
func (c *call) classifyDo(err error) error {
	if e, ok := c.cancelled(); ok {
		return e
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return upstream.NewError(upstream.MsgOllamaTimeout, c.hostPort)
	}
	return upstream.NewError(upstream.MsgOllamaUnreachable, c.hostPort)
}

// classifyRead maps a failure while reading the response body. A read that
// fails any other way is a dropped connection: the stream ended without its
// terminal event.
func (c *call) classifyRead(err error) error {
	if e, ok := c.cancelled(); ok {
		return e
	}
	if isCapErr(err) {
		return upstream.NewError(upstream.MsgStreamCap)
	}
	return upstream.NewError(upstream.MsgOllamaTruncated)
}

// meteredBody is the response body as the decoder reads it: it counts the total
// stream bytes against the cap and feeds the idle timer on every read that
// returns bytes.
type meteredBody struct {
	rc  io.ReadCloser
	wd  *watchdog
	max int64
	n   int64
}

func (m *meteredBody) Read(p []byte) (int, error) {
	n, err := m.rc.Read(p)
	if n > 0 {
		m.wd.touch()
		m.n += int64(n)
		if m.n > m.max {
			return n, errStreamCap
		}
	}
	return n, err
}

func (m *meteredBody) Close() error { return m.rc.Close() }
