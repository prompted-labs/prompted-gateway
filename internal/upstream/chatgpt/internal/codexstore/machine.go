package codexstore

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prompted-labs/prompted-gateway/internal/observability"
)

// The re-read machine constants.
const (
	expirySkew      = 60 * time.Second // a token is treated as expired this long before exp
	proactiveWindow = 5 * time.Minute  // within this of exp, a re-read is allowed before use
	rereadFloor     = 30 * time.Second // at most one re-read per floor, process-wide
	rereadTimeout   = 10 * time.Second // bound on one shared re-read, whatever its callers do
	drainLimit      = 64 << 10         // bytes of a 401 body read before it is closed
)

// Store is the read-only login store and its re-read machine. It is safe for
// concurrent use.
type Store struct {
	path   string
	clock  Clock
	logger *slog.Logger

	cur atomic.Pointer[snapshot] // the current pair; replaced whole

	mu         sync.Mutex
	flight     *flight   // the re-read in progress, if any
	lastReread time.Time // start of the last re-read (the floor)
	hasReread  bool

	joined atomic.Int64 // callers that joined an in-progress re-read (test observation)
}

type flight struct {
	done chan struct{}
	err  error
}

// Option configures Open.
type Option func(*Store)

// WithLogger sets the logger for the account-changed WARN. It should be the
// gateway's redacting logger; the record carries a boolean and nothing else.
func WithLogger(l *slog.Logger) Option { return func(s *Store) { s.logger = l } }

// WithClock replaces the wall clock (tests).
func WithClock(c Clock) Option { return func(s *Store) { s.clock = c } }

// Open resolves the store location, reads the store once (with the transient
// retry) and applies every store check. A failure is a *StoreError (or an
// environment error from the location rule); the caller maps it to startup exit
// 2 or 3 and never falls back to another upstream. An expired token is not a
// failure here: each request then gets the expired-store error without an
// upstream call.
func Open(ctx context.Context, opts ...Option) (*Store, error) {
	dir, err := storeDir()
	if err != nil {
		return nil, err
	}
	s := &Store{path: storePath(dir), clock: RealClock{}, logger: slog.New(slog.DiscardHandler)}
	for _, o := range opts {
		o(s)
	}
	snap, err := load(ctx, s.path, s.clock)
	if err != nil {
		return nil, err
	}
	s.cur.Store(snap)
	return s, nil
}

// Path returns the store file location, for the caller's messages (it is a
// location, not a credential).
func (s *Store) Path() string { return s.path }

// Format keeps every fmt verb from walking the struct.
func (*Store) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, "codexstore.Store") }

// String implements fmt.Stringer.
func (*Store) String() string { return "codexstore.Store" }

// stamp applies the host pin and sets the credential headers on req for one
// attempt. See checkPinned for the refusals. It is unexported on purpose: the
// exported surface takes no *http.Request, so the only way a request reaches the
// credential is Do's own build callback.
func (s *Store) stamp(req *http.Request) error {
	_, err := s.authorize(req)
	return err
}

// authorize is stamp that also returns the pair it used, so Do can tell
// whether a later re-read produced a different token.
func (s *Store) authorize(req *http.Request) (*snapshot, error) {
	if err := checkPinned(req); err != nil {
		return nil, err
	}
	p := s.cur.Load()
	if req.Header == nil {
		req.Header = http.Header{}
	}
	req.Header.Set("Authorization", "Bearer "+p.token.value())
	if p.hasAccount {
		req.Header.Set("ChatGPT-Account-ID", p.account.value())
	}
	return p, nil
}

// Do runs one upstream request under the re-read rule.
//
//  1. The credential check runs first: before any request is built or sent, an
//     expired token (60 s skew) gets the expired-store error, and a token in its
//     last 5 minutes may be re-read first, subject to the floor.
//  2. build makes a fresh request for each attempt; the authorizer is applied to it.
//  3. send performs it. A response that is not 401 is returned as is.
//  4. On a 401 the store is re-read (at most once per floor, shared by every
//     concurrent caller). Only if that gives a token different from the one this
//     attempt used is the request built and sent once more. A second 401, or no
//     new token, gives the expired-store error (errors.Is(err, ErrStoreExpired)).
//     There is never a third attempt.
//
// A caller never sees a 401 response: it gets the expired-store error instead.
func (s *Store) Do(ctx context.Context, build func() (*http.Request, error), send func(*http.Request) (*http.Response, error)) (*http.Response, error) {
	if err := s.ready(ctx); err != nil {
		return nil, err
	}
	for attempt := 0; ; attempt++ {
		req, err := build()
		if err != nil {
			return nil, err
		}
		used, err := s.authorize(req)
		if err != nil {
			return nil, err
		}
		resp, err := send(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusUnauthorized {
			return resp, nil
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, drainLimit))
		_ = resp.Body.Close()
		if attempt >= 1 {
			return nil, errExpired
		}
		if err := s.rejected(ctx, used); err != nil {
			return nil, err
		}
	}
}

// ready is the pre-request credential check.
func (s *Store) ready(ctx context.Context) error {
	p := s.cur.Load()
	if s.clock.Now().Before(p.exp.Add(-proactiveWindow)) {
		return nil
	}
	rerr := s.reread(ctx)
	p = s.cur.Load()
	if s.clock.Now().Before(p.exp.Add(-expirySkew)) {
		return nil // still usable; a failed proactive re-read changes nothing
	}
	if rerr != nil {
		return rerr
	}
	return errExpired
}

// rejected handles an upstream 401 for an attempt that used pair used. It
// returns nil when the caller should retry (the store now holds a different
// token), and an error (the expired-store error, or the typed re-read failure)
// otherwise.
func (s *Store) rejected(ctx context.Context, used *snapshot) error {
	if !s.cur.Load().token.equal(used.token) {
		return nil // another caller's re-read already swapped in a newer token
	}
	if err := s.reread(ctx); err != nil {
		return err
	}
	if s.cur.Load().token.equal(used.token) {
		return errExpired
	}
	return nil
}

// reread brings the store up to date, single-flight and floored. A caller that
// arrives while a re-read runs waits for it and shares its result; a caller that
// arrives inside the floor returns nil without reading (the caller compares the
// state it sees). The read itself runs on a context detached from the caller's
// cancellation, so one caller leaving cannot fail the others.
func (s *Store) reread(ctx context.Context) error {
	s.mu.Lock()
	if f := s.flight; f != nil {
		s.mu.Unlock()
		s.joined.Add(1)
		return f.wait(ctx)
	}
	now := s.clock.Now()
	if s.hasReread && now.Sub(s.lastReread) < rereadFloor {
		s.mu.Unlock()
		return nil
	}
	f := &flight{done: make(chan struct{})}
	s.flight, s.lastReread, s.hasReread = f, now, true
	s.mu.Unlock()

	fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rereadTimeout)
	go func() {
		defer cancel()
		f.err = s.doReread(fctx)
		s.mu.Lock()
		s.flight = nil
		s.mu.Unlock()
		close(f.done)
	}()
	return f.wait(ctx)
}

func (f *flight) wait(ctx context.Context) error {
	select {
	case <-f.done:
		return f.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// doReread reads the store, re-running every store check, and swaps the
// pair in whole. A failed read leaves the held pair untouched.
func (s *Store) doReread(ctx context.Context) error {
	snap, err := load(ctx, s.path, s.clock)
	if err != nil {
		return err
	}
	old := s.cur.Load()
	s.cur.Store(snap)
	if old.hasAccount != snap.hasAccount || !old.account.equal(snap.account) {
		s.logger.LogAttrs(ctx, slog.LevelWarn, observability.EventWarnAccountChanged,
			slog.String("event", observability.EventWarnAccountChanged),
			slog.Int("log_schema", observability.LogSchema),
			slog.Bool("credential_account_changed", true),
		)
	}
	return nil
}
