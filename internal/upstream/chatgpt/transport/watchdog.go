package transport

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/prompted-labs/prompted-gateway/internal/stream"
)

// Sentinel causes. They are internal: classification turns each into a typed
// error, so none of their text reaches a client.
var (
	errFirstEventTimeout = errors.New("chatgpt transport: first event timer fired")
	errIdleTimeout       = errors.New("chatgpt transport: idle timer fired")
	errTotalTimeout      = errors.New("chatgpt transport: total timer fired")
	errReleased          = errors.New("chatgpt transport: call released")
	errStreamCap         = errors.New("chatgpt transport: stream byte cap")
	errLineCap           = errors.New("chatgpt transport: line cap")
	errEventCap          = errors.New("chatgpt transport: event cap")
)

func timerOf(cause error) (Timer, bool) {
	switch {
	case errors.Is(cause, errFirstEventTimeout):
		return TimerFirstEvent, true
	case errors.Is(cause, errIdleTimeout):
		return TimerIdle, true
	case errors.Is(cause, errTotalTimeout):
		return TimerTotal, true
	}
	return TimerNone, false
}

func capOf(err error) (Cap, bool) {
	switch {
	case errors.Is(err, errLineCap):
		return CapLine, true
	case errors.Is(err, errEventCap):
		return CapEvent, true
	case errors.Is(err, errStreamCap):
		return CapStream, true
	}
	return CapNone, false
}

type wdCmd int

const (
	cmdArmFirst wdCmd = iota
	cmdEnsureFirst
	cmdStopFirst
	cmdByte
)

// watchdog owns the first-event, idle and total timers for one upstream call.
// One goroutine owns every timer, so there is no timer lock; the reader talks to
// it through cmds.
//
//   - FIRST-EVENT (120 s): armed when a request body has been written (re-armed
//     if the single 401 retry writes another), stopped at the first upstream SSE
//     event whose own name is not in the Responses prelude set
//     {response.created, response.in_progress}.
//   - IDLE (300 s): runs on raw body bytes. It does not exist before the first
//     body byte and is reset on every read that returns bytes (the prelude and
//     comment lines included).
//   - TOTAL (30 min): armed at start.
//
// A fire cancels the request context with a sentinel cause; the blocked read or
// Do returns and classification maps the cause to a typed error.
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
				switch {
				case firstStopped:
				case firstT == nil:
					firstT = w.clock.NewTimer(w.firstD)
					firstC = firstT.C()
				default:
					firstT.Reset(w.firstD)
				}
			case cmdEnsureFirst:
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

func (w *watchdog) armFirst()    { w.send(cmdArmFirst) }
func (w *watchdog) ensureFirst() { w.send(cmdEnsureFirst) }
func (w *watchdog) stopFirst()   { w.send(cmdStopFirst) }
func (w *watchdog) touch()       { w.send(cmdByte) }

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
// watchdog and the classification that turns a transport or read failure into a
// typed error.
type call struct {
	parent context.Context
	ctx    context.Context
	cancel context.CancelCauseFunc
	wd     *watchdog
	once   sync.Once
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
// kind, the client's own cancellation to the parent context's error, a release
// to ErrClosed.
func (c *call) cancelled() (error, bool) {
	cause := context.Cause(c.ctx)
	if t, ok := timerOf(cause); ok {
		return &Error{kind: KindTimeout, timer: t}, true
	}
	if pe := c.parent.Err(); pe != nil {
		return pe, true
	}
	if errors.Is(cause, errReleased) {
		return ErrClosed, true
	}
	return nil, false
}

// classifyDo maps an http.Client.Do failure (before any response). A connect or
// TLS timeout is "unreachable", as is any other failure to get a response that
// is not a timer or a cancellation.
func (c *call) classifyDo() error {
	if e, ok := c.cancelled(); ok {
		return e
	}
	return newError(KindUnreachable)
}

// classifyRead maps a failure while reading the response body. A read that fails
// any other way is a dropped connection.
func (c *call) classifyRead(err error) error {
	if e, ok := c.cancelled(); ok {
		return e
	}
	if k, ok := capOf(err); ok {
		return &Error{kind: KindCap, cap: k}
	}
	return newError(KindTruncated)
}
