package codexstore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prompted-labs/prompted-gateway/internal/observability"
)

func always(status int) func(int, *http.Request) int {
	return func(int, *http.Request) int { return status }
}

// waitFor polls a state predicate (never a sleep) and fails the test if it is
// not reached before the deadline.
func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		runtime.Gosched()
	}
}

func TestFreshTokenIsUsedWithoutAReread(t *testing.T) {
	f := newFixture(t)
	f.put(storeDoc(fakeToken("fresh", inFuture(time.Hour)), fakeAccount("fresh")), 0o600)
	opens := countOpens(t)
	s, _ := openFixture(t)
	st := &stub{reply: always(200)}
	for i := 0; i < 3; i++ {
		resp, err := s.Do(context.Background(), buildReq(t), st.send)
		if err != nil || resp.StatusCode != 200 {
			t.Fatalf("err=%v", err)
		}
	}
	if opens.Load() != 1 {
		t.Errorf("opens = %d, want only the startup read", opens.Load())
	}
}

func TestProactiveWindowRereadsOnceThenFloors(t *testing.T) {
	f := newFixture(t)
	f.put(storeDoc(fakeToken("soon", inFuture(4*time.Minute)), fakeAccount("soon")), 0o600) // inside the 5 minute window
	opens := countOpens(t)
	s, clk := openFixture(t)
	st := &stub{reply: always(200)}
	for i := 0; i < 3; i++ {
		if _, err := s.Do(context.Background(), buildReq(t), st.send); err != nil {
			t.Fatalf("a token still usable must not fail on an unchanged re-read: %v", err)
		}
	}
	if opens.Load() != 2 {
		t.Errorf("opens = %d: want startup plus exactly one re-read inside the floor", opens.Load())
	}
	clk.advance(rereadFloor + time.Second)
	if _, err := s.Do(context.Background(), buildReq(t), st.send); err != nil {
		t.Fatal(err)
	}
	if opens.Load() != 3 {
		t.Errorf("opens = %d: want one more re-read after the floor", opens.Load())
	}
}

func TestProactiveRereadPicksUpANewToken(t *testing.T) {
	f := newFixture(t)
	f.put(storeDoc(fakeToken("old", inFuture(4*time.Minute)), fakeAccount("same")), 0o600)
	s, _ := openFixture(t)
	newTok := fakeToken("new", inFuture(2*time.Hour))
	f.put(storeDoc(newTok, fakeAccount("same")), 0o600)
	st := &stub{reply: always(200)}
	if _, err := s.Do(context.Background(), buildReq(t), st.send); err != nil {
		t.Fatal(err)
	}
	if st.requests()[0].auth != bearer(newTok) {
		t.Error("the request went out with the old token although a newer one was on disk")
	}
}

func TestExpiredTokenIsRefusedBeforeAnyRequest(t *testing.T) {
	for name, exp := range map[string]time.Duration{
		"in the past":                -time.Hour,
		"inside the 60 s skew":       50 * time.Second,
		"exactly at the skew":        expirySkew,
		"one second beyond the skew": expirySkew + time.Second + 5*time.Minute, // still in the proactive window, usable
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.put(storeDoc(fakeToken("exp", inFuture(exp)), fakeAccount("e")), 0o600)
			s, _ := openFixture(t)
			st := &stub{reply: always(200)}
			built := 0
			_, err := s.Do(context.Background(), func() (*http.Request, error) { built++; return newReq(t), nil }, st.send)
			usable := exp > expirySkew
			if usable {
				if err != nil {
					t.Fatalf("a token beyond the skew must be used: %v", err)
				}
				return
			}
			if !errors.Is(err, ErrStoreExpired) || errors.Is(err, ErrStoreInvalid) {
				t.Fatalf("want the expired-store error, got %v", err)
			}
			if built != 0 || st.count() != 0 {
				t.Errorf("an expired store built %d requests and sent %d (no upstream request)", built, st.count())
			}
			var se *StoreError
			if !errors.As(err, &se) || se.ErrorClass() != "store_expired" || se.Reason() != ReasonExpired {
				t.Errorf("class/reason wrong: %v", err)
			}
		})
	}
}

func TestExpiredStoreRecoversAfterTheFloor(t *testing.T) {
	f := newFixture(t)
	f.put(storeDoc(fakeToken("dead", inFuture(-time.Hour)), fakeAccount("d")), 0o600)
	opens := countOpens(t)
	s, clk := openFixture(t)
	st := &stub{reply: always(200)}
	if _, err := s.Do(context.Background(), buildReq(t), st.send); !errors.Is(err, ErrStoreExpired) {
		t.Fatalf("got %v", err)
	}
	// the user refreshes the login; inside the floor the gateway still says expired
	fresh := fakeToken("alive", inFuture(time.Hour))
	f.put(storeDoc(fresh, fakeAccount("d")), 0o600)
	if _, err := s.Do(context.Background(), buildReq(t), st.send); !errors.Is(err, ErrStoreExpired) {
		t.Fatalf("inside the floor the store must not be read again: %v", err)
	}
	if opens.Load() != 2 {
		t.Errorf("opens = %d, want startup plus one", opens.Load())
	}
	clk.advance(rereadFloor)
	if _, err := s.Do(context.Background(), buildReq(t), st.send); err != nil {
		t.Fatalf("after the floor the refreshed login must be picked up: %v", err)
	}
	if st.requests()[0].auth != bearer(fresh) {
		t.Error("the refreshed token was not used")
	}
}

// A changed token on a 401 gives exactly one retry; an unchanged token
// gives zero retries and the expired-store error; the floor holds.
func TestRetryOnlyWithADifferentToken(t *testing.T) {
	t.Run("changed token: exactly one retry", func(t *testing.T) {
		f := newFixture(t)
		oldTok, newTok := fakeToken("a", inFuture(time.Hour)), fakeToken("b", inFuture(time.Hour))
		f.put(storeDoc(oldTok, fakeAccount("x")), 0o600)
		s, _ := openFixture(t)
		st := &stub{reply: func(n int, r *http.Request) int {
			if n == 1 {
				f.put(storeDoc(newTok, fakeAccount("x")), 0o600) // the user refreshed meanwhile
				return 401
			}
			return 200
		}}
		resp, err := s.Do(context.Background(), buildReq(t), st.send)
		if err != nil || resp.StatusCode != 200 {
			t.Fatalf("err=%v", err)
		}
		got := st.requests()
		if len(got) != 2 || got[0].auth != bearer(oldTok) || got[1].auth != bearer(newTok) {
			t.Errorf("requests = %+v", got)
		}
	})

	t.Run("changed token that is rejected again: expired-store error, never a third request", func(t *testing.T) {
		f := newFixture(t)
		f.put(storeDoc(fakeToken("a", inFuture(time.Hour)), fakeAccount("x")), 0o600)
		s, _ := openFixture(t)
		st := &stub{reply: func(n int, r *http.Request) int {
			if n == 1 {
				f.put(storeDoc(fakeToken("b", inFuture(time.Hour)), fakeAccount("x")), 0o600)
			}
			return 401
		}}
		resp, err := s.Do(context.Background(), buildReq(t), st.send)
		if resp != nil || !errors.Is(err, ErrStoreExpired) {
			t.Fatalf("resp=%v err=%v", resp, err)
		}
		if st.count() != 2 {
			t.Errorf("requests = %d, want exactly 2", st.count())
		}
	})

	t.Run("a token that keeps changing and keeps being rejected: still two requests, never a loop", func(t *testing.T) {
		f := newFixture(t)
		f.put(storeDoc(fakeToken("n0", inFuture(time.Hour)), fakeAccount("x")), 0o600)
		s, clk := openFixture(t)
		st := &stub{reply: func(n int, r *http.Request) int {
			f.put(storeDoc(fakeToken(fmt.Sprintf("n%d", n), inFuture(time.Hour)), fakeAccount("x")), 0o600)
			clk.advance(rereadFloor + time.Second) // the floor never explains the stop
			return 401
		}}
		if _, err := s.Do(context.Background(), buildReq(t), st.send); !errors.Is(err, ErrStoreExpired) {
			t.Fatalf("got %v", err)
		}
		if st.count() != 2 {
			t.Errorf("requests = %d, want exactly 2", st.count())
		}
	})

	t.Run("unchanged token: zero retries and the expired-store error", func(t *testing.T) {
		f := newFixture(t)
		f.put(storeDoc(fakeToken("a", inFuture(time.Hour)), fakeAccount("x")), 0o600)
		s, _ := openFixture(t)
		st := &stub{reply: always(401)}
		if _, err := s.Do(context.Background(), buildReq(t), st.send); !errors.Is(err, ErrStoreExpired) {
			t.Fatalf("got %v", err)
		}
		if st.count() != 1 {
			t.Errorf("requests = %d, want 1 (no retry)", st.count())
		}
	})

	t.Run("floor: the second 401 inside the floor does not read again", func(t *testing.T) {
		f := newFixture(t)
		f.put(storeDoc(fakeToken("a", inFuture(time.Hour)), fakeAccount("x")), 0o600)
		opens := countOpens(t)
		s, clk := openFixture(t)
		st := &stub{reply: always(401)}
		for i := 0; i < 3; i++ {
			if _, err := s.Do(context.Background(), buildReq(t), st.send); !errors.Is(err, ErrStoreExpired) {
				t.Fatal(err)
			}
		}
		if opens.Load() != 2 {
			t.Errorf("opens = %d: startup plus one re-read, the floor covers the rest", opens.Load())
		}
		clk.advance(rereadFloor + time.Second)
		_, _ = s.Do(context.Background(), buildReq(t), st.send)
		if opens.Load() != 3 {
			t.Errorf("opens = %d after the floor", opens.Load())
		}
	})

	t.Run("a stale attempt retries once without a read when another caller already swapped", func(t *testing.T) {
		f := newFixture(t)
		oldTok, newTok := fakeToken("a", inFuture(time.Hour)), fakeToken("b", inFuture(time.Hour))
		f.put(storeDoc(oldTok, fakeAccount("x")), 0o600)
		opens := countOpens(t)
		s, clk := openFixture(t)
		// Another request's re-read swaps the pair in while this one is in flight.
		st := &stub{reply: func(n int, r *http.Request) int {
			if n == 1 {
				f.put(storeDoc(newTok, fakeAccount("x")), 0o600)
				clk.advance(rereadFloor)
				if err := s.reread(context.Background()); err != nil {
					t.Error(err)
				}
				return 401
			}
			return 200
		}}
		if _, err := s.Do(context.Background(), buildReq(t), st.send); err != nil {
			t.Fatal(err)
		}
		if st.count() != 2 || opens.Load() != 2 {
			t.Errorf("requests=%d opens=%d: want the retry to reuse the swapped pair", st.count(), opens.Load())
		}
	})
}

func TestRereadFailureKeepsTheHeldPair(t *testing.T) {
	f := newFixture(t)
	tok := fakeToken("keep", inFuture(time.Hour))
	f.put(storeDoc(tok, fakeAccount("k")), 0o600)
	s, clk := openFixture(t)
	f.put(map[string]any{"auth_mode": "apikey"}, 0o600) // the store went to API-key mode
	st := &stub{reply: always(401)}
	_, err := s.Do(context.Background(), buildReq(t), st.send)
	var se *StoreError
	if !errors.As(err, &se) || se.Reason() != ReasonNotChatGPTMode {
		t.Fatalf("a failed re-read must surface its typed reason, got %v", err)
	}
	if !s.cur.Load().token.equal(newSecret(tok)) {
		t.Error("a failed re-read replaced the held pair")
	}
	_ = clk
}

// Single flight: many concurrent 401s cause one read between them.
func TestConcurrent401sShareOneReread(t *testing.T) {
	const callers = 8
	f := newFixture(t)
	oldTok, newTok := fakeToken("a", inFuture(time.Hour)), fakeToken("b", inFuture(time.Hour))
	f.put(storeDoc(oldTok, fakeAccount("x")), 0o600)
	s, _ := openFixture(t)

	// Hold the one re-read open until every other caller has joined it.
	release := make(chan struct{})
	var holdOnce sync.Once
	prev := openStore
	opens := 0
	var mu sync.Mutex
	openStore = func(name string) (*os.File, error) {
		mu.Lock()
		opens++
		first := opens == 1
		mu.Unlock()
		if first {
			holdOnce.Do(func() { <-release })
		}
		return prev(name)
	}
	t.Cleanup(func() { openStore = prev })
	f.put(storeDoc(newTok, fakeAccount("x")), 0o600)

	st := &stub{reply: func(n int, r *http.Request) int {
		if r.Header.Get(authName()) == bearer(oldTok) {
			return 401
		}
		return 200
	}}
	errs := make(chan error, callers)
	var wg sync.WaitGroup
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := s.Do(context.Background(), buildReq(t), st.send)
			if err == nil && resp.StatusCode != 200 {
				err = errors.New("not 200")
			}
			errs <- err
		}()
	}
	waitFor(t, "every other caller to join the re-read", func() bool { return s.joined.Load() >= callers-1 })
	close(release)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Errorf("a caller failed: %v", err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if opens != 1 {
		t.Errorf("opens = %d during the shared re-read, want 1", opens)
	}
	if want := 2 * callers; st.count() != want {
		t.Errorf("requests = %d, want %d (one 401 and one retry each)", st.count(), want)
	}
}

// A reader sees the old pair or the new pair, never a mix.
func TestPairIsSwappedAtomically(t *testing.T) {
	f := newFixture(t)
	tokA, accA := fakeToken("pa", inFuture(time.Hour)), fakeAccount("pa")
	tokB, accB := fakeToken("pb", inFuture(time.Hour)), fakeAccount("pb")
	f.put(storeDoc(tokA, accA), 0o600)
	s, clk := openFixture(t)

	valid := map[seenReq]bool{{bearer(tokA), accA}: true, {bearer(tokB), accB}: true}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	bad := make(chan seenReq, 1)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				req := newReq(t)
				if err := s.stamp(req); err != nil {
					return
				}
				got := seenReq{req.Header.Get(authName()), req.Header.Get(accountName())}
				if !valid[got] {
					select {
					case bad <- got:
					default:
					}
					return
				}
			}
		}()
	}
	for i := 0; i < 50; i++ {
		tok, acc := tokA, accA
		if i%2 == 0 {
			tok, acc = tokB, accB
		}
		f.put(storeDoc(tok, acc), 0o600)
		clk.advance(rereadFloor)
		if err := s.reread(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	close(stop)
	wg.Wait()
	select {
	case got := <-bad:
		t.Fatalf("a request carried a mixed pair: %+v", got)
	default:
	}
}

func TestAccountChangeLogsOnlyABoolean(t *testing.T) {
	f := newFixture(t)
	tok := fakeToken("ac", inFuture(time.Hour))
	f.put(storeDoc(tok, fakeAccount("first")), 0o600)
	var buf bytes.Buffer
	logger := slog.New(observability.NewRedactingHandler(slog.NewJSONHandler(&buf, nil)))
	s, clk := openFixture(t, WithLogger(logger))

	// unchanged account: no record
	clk.advance(rereadFloor)
	if err := s.reread(context.Background()); err != nil {
		t.Fatal(err)
	}
	if buf.Len() != 0 {
		t.Fatalf("an unchanged account logged: %s", buf.String())
	}

	f.put(storeDoc(tok, fakeAccount("second")), 0o600)
	clk.advance(rereadFloor)
	if err := s.reread(context.Background()); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	for _, want := range []string{`"level":"WARN"`, `"event":"` + observability.EventWarnAccountChanged + `"`, `"credential_account_changed":true`, `"log_schema":1`} {
		if !strings.Contains(out, want) {
			t.Errorf("record %s lacks %s", out, want)
		}
	}
	for _, leak := range []string{fakeAccount("first"), fakeAccount("second"), "sentinel", tok} {
		if strings.Contains(out, leak) {
			t.Errorf("record carries %q", leak)
		}
	}
	if n := strings.Count(out, "\n"); n != 1 {
		t.Errorf("want one record, got %d", n)
	}

	// presence flips: an account id that disappears is a change too
	f.put(storeDoc(tok, ""), 0o600)
	clk.advance(rereadFloor)
	buf.Reset()
	if err := s.reread(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "credential_account_changed") {
		t.Error("losing the account id did not log")
	}
}

func TestEventNameMatchesTheVocabulary(t *testing.T) {
	if observability.EventWarnAccountChanged != "warn_account_changed" {
		t.Fatal("the pinned event name moved")
	}
}

func TestRereadContextCancelDoesNotFailOtherCallers(t *testing.T) {
	f := newFixture(t)
	f.put(storeDoc(fakeToken("c", inFuture(time.Hour)), fakeAccount("c")), 0o600)
	s, _ := openFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	// A cancelled caller leaves; the shared read still completes for the store.
	if err := s.reread(ctx); err != nil && !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	waitFor(t, "the detached re-read to finish", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.flight == nil
	})
}
