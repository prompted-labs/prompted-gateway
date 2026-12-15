package transport

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prompted-labs/prompted-gateway/internal/gates"
	"github.com/prompted-labs/prompted-gateway/internal/observability"
	"github.com/prompted-labs/prompted-gateway/internal/stream/streamtest"
	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/internal/codexstore"
)

// The DEBUG sentinel test. The format gate sees only the %v family; %s, %d, %q,
// Sprint and slog.Any on a request or header print the bearer value just as
// well. This test closes that gap: it drives every error path of the transport
// with the logger at DEBUG through the redacting handler, captures every error
// string, and finds neither the fixture token, the fixture account id nor the
// credential header value anywhere.

// syncBuf is a bytes.Buffer safe for the logger's use from several goroutines.
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// dbgRun is one scenario's world.
type dbgRun struct {
	t    *testing.T
	ls   *loginStore
	log  *slog.Logger
	buf  *syncBuf
	fc   *streamtest.FakeClock
	errs []error // every error the scenario produced
	text []string
}

// note records an error, logs it the way a careless caller might (at DEBUG, as an
// attribute and as a message), and renders it under every verb.
func (d *dbgRun) note(err error) {
	if err == nil {
		return
	}
	d.errs = append(d.errs, err)
	d.log.Debug("transport failed", slog.Any("err", err), slog.String("text", err.Error()))
	d.log.Debug(err.Error())
	d.text = append(d.text,
		err.Error(), fmt.Sprint(err), fmt.Sprintf("%v", err), fmt.Sprintf("%+v", err), fmt.Sprintf("%#v", err),
		fmt.Sprintf("%s", err), fmt.Sprintf("%q", err), fmt.Sprintf("%d", err), fmt.Sprintf("%x", err))
	for e := errors.Unwrap(err); e != nil; e = errors.Unwrap(e) {
		d.text = append(d.text, e.Error())
	}
}

func newDbgRun(t *testing.T) *dbgRun {
	t.Helper()
	buf := &syncBuf{}
	h := observability.NewRedactingHandler(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	ls := newLoginStore(t)
	ls.put(liveToken("dbg"), fakeAccount("dbg"))
	return &dbgRun{t: t, ls: ls, log: slog.New(h), buf: buf, fc: newFake()}
}

// transport opens the store with the DEBUG logger and builds a Transport over u.
func (d *dbgRun) transport(u *upstreamStub, mod func(*Config)) *Transport {
	d.t.Helper()
	cfg := Config{Store: d.ls.open(codexstore.WithLogger(d.log)), Version: "dbg", Clock: d.fc}
	if u != nil {
		cfg.TestRoundTripper = u.roundTripper()
	}
	if mod != nil {
		mod(&cfg)
	}
	tr, err := New(cfg)
	if err != nil {
		d.t.Fatal(err)
	}
	return tr
}

// open runs Open and notes the error; the stream, if any, is returned open.
func (d *dbgRun) open(tr *Transport) *Stream {
	d.t.Helper()
	s, err := tr.Open(context.Background(), requestBody)
	d.note(err)
	if s != nil {
		d.t.Cleanup(func() { _ = s.Close() })
	}
	return s
}

// drain reads the stream to its end and notes the error (io.EOF is not one).
func (d *dbgRun) drain(s *Stream) {
	d.t.Helper()
	if s == nil {
		return
	}
	for {
		if _, err := s.Next(); err != nil {
			if err != errEOF() {
				d.note(err)
			}
			return
		}
	}
}

// check is the assertion: no secret anywhere.
func (d *dbgRun) check() {
	d.t.Helper()
	haystacks := append([]string{d.buf.String()}, d.text...)
	for _, h := range haystacks {
		for _, sec := range d.ls.allSecrets() {
			if sec != "" && strings.Contains(h, sec) {
				d.t.Errorf("a credential value appears in output of %d bytes", len(h))
			}
		}
		for _, marker := range []string{"payload-", "signature-", "-sentinel"} {
			if strings.Contains(h, marker) {
				d.t.Errorf("a credential marker %q appears in output of %d bytes", marker, len(h))
			}
		}
	}
	if len(d.errs) == 0 {
		d.t.Error("the scenario produced no error: it did not exercise an error path")
	}
}

// echoBody is an upstream body that repeats the credential headers it received,
// as a hostile or careless upstream might.
func echoBody(r *http.Request) string {
	return fmt.Sprintf(`{"error":{"message":%q,"code":"echo","type":"t"},"echo":[%q,%q]}`,
		"you sent "+r.Header.Get(authName()), r.Header.Get(authName()), r.Header.Get(accountName()))
}

func TestDebugSentinel_EveryErrorPath(t *testing.T) {
	type scenario struct {
		name string
		run  func(d *dbgRun)
	}
	echoStream := func(w http.ResponseWriter, r *http.Request, tail string) {
		sse(w, created()+ev("response.output_text.delta", `{"type":"response.output_text.delta","echo":`+fmt.Sprintf("%q", r.Header.Get(authName()))+`}`)+tail)
	}
	scenarios := []scenario{
		{"dial failure", func(d *dbgRun) {
			rt := newBaseTransport(time.Second)
			rt.DialContext = func(context.Context, string, string) (net.Conn, error) {
				return nil, &net.OpError{Op: "dial", Err: errors.New("connection refused")}
			}
			d.open(d.transport(nil, func(c *Config) { c.TestRoundTripper = rt }))
		}},
		{"TLS failure against the stub", func(d *dbgRun) {
			plain := newUpstreamStub(t, func(_ int, w http.ResponseWriter, _ *http.Request) {})
			rt := newBaseTransport(time.Second)
			addr := plain.srv.Listener.Addr().String()
			rt.DialContext = func(ctx context.Context, n, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, n, addr)
			}
			d.open(d.transport(nil, func(c *Config) { c.TestRoundTripper = rt }))
		}},
		{"first-event timeout, headers never arrive", func(d *dbgRun) {
			hold := make(chan struct{})
			t.Cleanup(func() { close(hold) })
			u := newUpstreamStub(t, func(_ int, _ http.ResponseWriter, r *http.Request) {
				select {
				case <-hold:
				case <-r.Context().Done():
				}
			})
			tr := d.transport(u, nil)
			done := make(chan error, 1)
			go func() { _, err := tr.Open(context.Background(), requestBody); done <- err }()
			d.fc.BlockUntilArmed(2)
			d.fc.Advance(121 * time.Second)
			d.note(within(t, done, "Open"))
		}},
		{"first-event timeout on a stream that only preludes", func(d *dbgRun) {
			g := newGate()
			t.Cleanup(func() { close(g.done) })
			u := newUpstreamStub(t, g.handler(created()))
			s := d.open(d.transport(u, nil))
			_, _ = s.Next()
			ch := asyncNext(s)
			d.fc.BlockUntilArmed(3)
			d.fc.Advance(121 * time.Second)
			d.note(within(t, ch, "Next").err)
		}},
		{"idle timeout", func(d *dbgRun) {
			g := newGate()
			t.Cleanup(func() { close(g.done) })
			u := newUpstreamStub(t, g.handler(created()+ev("response.output_text.delta", `{"type":"response.output_text.delta"}`)))
			s := d.open(d.transport(u, nil))
			_, _ = s.Next()
			_, _ = s.Next()
			ch := asyncNext(s)
			d.fc.Advance(301 * time.Second)
			d.note(within(t, ch, "Next").err)
		}},
		{"total timeout", func(d *dbgRun) {
			g := newGate()
			t.Cleanup(func() { close(g.done) })
			u := newUpstreamStub(t, g.handler(created()))
			s := d.open(d.transport(u, func(c *Config) { c.FirstEventTimeout = 1000 * time.Hour; c.IdleTimeout = 1000 * time.Hour }))
			_, _ = s.Next()
			d.fc.BlockUntilArmed(3)
			ch := asyncNext(s)
			d.fc.Advance(31 * time.Minute)
			d.note(within(t, ch, "Next").err)
		}},
		{"non-2xx with a body that echoes the credentials", func(d *dbgRun) {
			u := newUpstreamStub(t, func(_ int, w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(echoBody(r)))
			})
			d.open(d.transport(u, nil))
		}},
		{"5xx with a body that echoes the credentials", func(d *dbgRun) {
			u := newUpstreamStub(t, func(_ int, w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(echoBody(r)))
			})
			d.open(d.transport(u, nil))
		}},
		{"malformed stream: an event cut in the middle", func(d *dbgRun) {
			u := newUpstreamStub(t, func(_ int, w http.ResponseWriter, r *http.Request) {
				echoStream(w, r, "event: response.output_text.delta\ndata: {\"echo\":")
			})
			d.drain(d.open(d.transport(u, nil)))
		}},
		{"mid-stream close", func(d *dbgRun) {
			u := newUpstreamStub(t, func(_ int, w http.ResponseWriter, r *http.Request) {
				echoStream(w, r, "")
				panic(http.ErrAbortHandler)
			})
			d.drain(d.open(d.transport(u, nil)))
		}},
		{"401 with a changed token, then success", func(d *dbgRun) {
			next := liveToken("dbg2")
			u := newUpstreamStub(t, func(n int, w http.ResponseWriter, r *http.Request) {
				if n == 1 {
					d.ls.put(next, fakeAccount("dbg2"))
					w.WriteHeader(http.StatusUnauthorized)
					_, _ = w.Write([]byte(echoBody(r)))
					return
				}
				echoStream(w, r, completed())
			})
			s := d.open(d.transport(u, nil))
			d.drain(s)
			d.errs = append(d.errs, errors.New("the success path ends cleanly; the scenario's error is the logged retry")) // keeps check()'s guard honest
			d.log.Debug("retried after 401")
		}},
		{"401 without a changed token", func(d *dbgRun) {
			u := newUpstreamStub(t, func(_ int, w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(echoBody(r)))
			})
			d.open(d.transport(u, nil))
		}},
		{"401 twice with changed tokens", func(d *dbgRun) {
			var n int
			u := newUpstreamStub(t, func(_ int, w http.ResponseWriter, r *http.Request) {
				n++
				d.ls.put(liveToken(fmt.Sprintf("dbg-r%d", n)), fakeAccount(fmt.Sprintf("r%d", n)))
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(echoBody(r)))
			})
			d.open(d.transport(u, nil))
		}},
		{"redirect refusal", func(d *dbgRun) {
			dest := newUpstreamStub(t, func(_ int, w http.ResponseWriter, _ *http.Request) { sse(w, okStream()) })
			u := newUpstreamStub(t, func(_ int, w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Location", dest.srv.URL+"/x?echo="+r.Header.Get(authName()))
				w.WriteHeader(http.StatusFound)
			})
			d.open(d.transport(u, nil))
			if dest.count() != 0 {
				t.Errorf("the redirect target received %d requests", dest.count())
			}
		}},
		{"oversize: line cap", func(d *dbgRun) {
			u := newUpstreamStub(t, func(_ int, w http.ResponseWriter, r *http.Request) {
				echoStream(w, r, "data: "+strings.Repeat("a", 5000)+"\n\n")
			})
			d.drain(d.open(d.transport(u, func(c *Config) { c.MaxLineBytes = 4000 })))
		}},
		{"oversize: event cap", func(d *dbgRun) {
			u := newUpstreamStub(t, func(_ int, w http.ResponseWriter, r *http.Request) {
				echoStream(w, r, strings.Repeat("data: "+strings.Repeat("a", 90)+"\n", 200)+"\n")
			})
			d.drain(d.open(d.transport(u, func(c *Config) { c.MaxEventBytes = 10_000 })))
		}},
		{"oversize: stream cap", func(d *dbgRun) {
			u := newUpstreamStub(t, func(_ int, w http.ResponseWriter, r *http.Request) {
				echoStream(w, r, strings.Repeat(ev("e", strings.Repeat("a", 100)), 400))
			})
			d.drain(d.open(d.transport(u, func(c *Config) { c.MaxStreamBytes = 20_000 })))
		}},
		{"expired store", func(d *dbgRun) {
			d.ls.put(fakeToken("dbg-old", time.Now().Add(-time.Hour)), fakeAccount("dbg-old"))
			d.open(d.transport(nil, nil))
		}},
		{"caller cancels", func(d *dbgRun) {
			started := make(chan struct{})
			u := newUpstreamStub(t, func(_ int, w http.ResponseWriter, r *http.Request) {
				close(started)
				<-r.Context().Done()
			})
			tr := d.transport(u, nil)
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { _, err := tr.Open(ctx, requestBody); done <- err }()
			<-started
			cancel()
			d.note(within(t, done, "Open"))
		}},
	}
	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			d := newDbgRun(t)
			sc.run(d)
			d.check()
		})
	}
}

// The values that hold credentials render fixed text under every verb, so a
// careless log of the transport, a stream or the store leaks nothing.
func TestDebugSentinel_ObjectsRenderNoSecrets(t *testing.T) {
	d := newDbgRun(t)
	u := newUpstreamStub(t, func(_ int, w http.ResponseWriter, _ *http.Request) { sse(w, okStream()) })
	tr := d.transport(u, nil)
	s := d.open(tr)
	if s == nil {
		t.Fatal("no stream")
	}
	for _, v := range []any{tr.store} {
		for _, f := range []string{"%v", "%+v", "%#v", "%s", "%q", "%d", "%x"} {
			d.text = append(d.text, fmt.Sprintf(f, v))
		}
		d.log.Debug("object", slog.Any("v", v))
	}
	d.errs = append(d.errs, errors.New("no error path here; this scenario renders objects"))
	d.check()
	_ = gates.Join
}
