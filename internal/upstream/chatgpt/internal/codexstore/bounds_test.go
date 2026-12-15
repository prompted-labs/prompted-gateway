package codexstore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Three boundaries that need their own tests. Each test states its bound in
// literal numbers, never through the package constant, so a mutation of the
// constant itself cannot move the test with it.

// The 60 s skew: a token whose exp is less than 60 s away is refused with the
// expired-store error before any request; one more than 60 s away is used. The
// values 30, 59 and 61 s are literals on purpose.
func TestExpirySkewIsSixtySeconds(t *testing.T) {
	for _, c := range []struct {
		name   string
		ahead  time.Duration
		usable bool
	}{
		{"30 s ahead", 30 * time.Second, false},
		{"59 s ahead", 59 * time.Second, false},
		{"61 s ahead", 61 * time.Second, true},
		{"90 s ahead", 90 * time.Second, true},
		{"2 min ahead", 2 * time.Minute, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			f.put(storeDoc(fakeToken("skew", inFuture(c.ahead)), fakeAccount("s")), 0o600)
			s, _ := openFixture(t)
			st := &stub{reply: always(200)}
			built := 0
			_, err := s.Do(context.Background(), func() (*http.Request, error) { built++; return newReq(t), nil }, st.send)
			if c.usable {
				if err != nil || st.count() != 1 {
					t.Fatalf("a token %s must be used: err=%v sent=%d", c.name, err, st.count())
				}
				return
			}
			if !errors.Is(err, ErrStoreExpired) {
				t.Fatalf("want the expired-store error, got %v", err)
			}
			if built != 0 || st.count() != 0 {
				t.Errorf("built %d and sent %d requests for a token inside the skew", built, st.count())
			}
		})
	}
}

// The constant itself carries the documented value (a second line of defence; the
// behavioural test above does not read it).
func TestExpirySkewConstant(t *testing.T) {
	if expirySkew != 60*time.Second {
		t.Fatalf("expirySkew = %v, the skew is 60 s", expirySkew)
	}
}

// bodyTracker counts how many response bodies were handed out and how many were
// closed, so a leaked connection shows as a difference.
type bodyTracker struct {
	opened, closed atomic.Int64
}

type trackedBody struct {
	io.Reader
	t *bodyTracker
}

func (b trackedBody) Close() error { b.t.closed.Add(1); return nil }

func (bt *bodyTracker) send(status func(n int) int) func(*http.Request) (*http.Response, error) {
	var n atomic.Int64
	return func(r *http.Request) (*http.Response, error) {
		bt.opened.Add(1)
		code := status(int(n.Add(1)))
		return &http.Response{
			StatusCode: code, Status: fmt.Sprint(code), Header: http.Header{},
			Body: trackedBody{Reader: strings.NewReader("stub body"), t: bt}, Request: r,
		}, nil
	}
}

// Every 401 body that Do swallows is closed; a response it returns is the
// caller's to close, so Do must not close that one.
func TestEvery401BodyIsClosed(t *testing.T) {
	t.Run("401 then 200 after a refresh: the 401 body is closed, the 200 body is not", func(t *testing.T) {
		f := newFixture(t)
		f.put(storeDoc(fakeToken("a", inFuture(time.Hour)), fakeAccount("x")), 0o600)
		s, _ := openFixture(t)
		var bt bodyTracker
		send := bt.send(func(n int) int {
			if n == 1 {
				f.put(storeDoc(fakeToken("b", inFuture(time.Hour)), fakeAccount("x")), 0o600)
				return 401
			}
			return 200
		})
		resp, err := s.Do(context.Background(), buildReq(t), send)
		if err != nil || resp.StatusCode != 200 {
			t.Fatalf("err=%v", err)
		}
		if bt.opened.Load() != 2 || bt.closed.Load() != 1 {
			t.Errorf("opened %d closed %d, want 2 and 1", bt.opened.Load(), bt.closed.Load())
		}
	})
	t.Run("401 with no new token: closed", func(t *testing.T) {
		f := newFixture(t)
		f.put(storeDoc(fakeToken("a", inFuture(time.Hour)), fakeAccount("x")), 0o600)
		s, _ := openFixture(t)
		var bt bodyTracker
		_, err := s.Do(context.Background(), buildReq(t), bt.send(func(int) int { return 401 }))
		if !errors.Is(err, ErrStoreExpired) {
			t.Fatalf("got %v", err)
		}
		if bt.opened.Load() != 1 || bt.closed.Load() != 1 {
			t.Errorf("opened %d closed %d, want 1 and 1", bt.opened.Load(), bt.closed.Load())
		}
	})
	t.Run("two 401s: both closed", func(t *testing.T) {
		f := newFixture(t)
		f.put(storeDoc(fakeToken("a", inFuture(time.Hour)), fakeAccount("x")), 0o600)
		s, _ := openFixture(t)
		var bt bodyTracker
		send := bt.send(func(n int) int {
			if n == 1 {
				f.put(storeDoc(fakeToken("b", inFuture(time.Hour)), fakeAccount("x")), 0o600)
			}
			return 401
		})
		if _, err := s.Do(context.Background(), buildReq(t), send); !errors.Is(err, ErrStoreExpired) {
			t.Fatalf("got %v", err)
		}
		if bt.opened.Load() != 2 || bt.closed.Load() != 2 {
			t.Errorf("opened %d closed %d, want 2 and 2", bt.opened.Load(), bt.closed.Load())
		}
	})
	t.Run("control: a non-401 response is returned open", func(t *testing.T) {
		f := newFixture(t)
		f.put(storeDoc(fakeToken("a", inFuture(time.Hour)), fakeAccount("x")), 0o600)
		s, _ := openFixture(t)
		var bt bodyTracker
		resp, err := s.Do(context.Background(), buildReq(t), bt.send(func(int) int { return 503 }))
		if err != nil || resp.StatusCode != 503 {
			t.Fatalf("err=%v", err)
		}
		if bt.closed.Load() != 0 {
			t.Errorf("Do closed a body it returned to the caller")
		}
	})
}

// The exp bound: a claim beyond 2^40 (or not finite) is a bad expiry, not a
// number to convert. exp 1e30 would otherwise be converted with an
// implementation-defined result.
func TestExpClaimBound(t *testing.T) {
	withExp := func(raw string) string {
		return b64(`{"alg":"none"}`) + "." + b64(`{"exp":`+raw+`}`) + "." + b64("signature-bound-sentinel")
	}
	for _, c := range []struct {
		name string
		raw  string
		ok   bool
	}{
		{"1e30", "1e30", false},
		{"1e300", "1e300", false},
		{"just over 2^40", "1099511627777", false},
		{"2^63", "9223372036854775808", false},
		{"zero", "0", false},
		{"negative", "-1", false},
		{"a string", `"1900000000"`, false},
		{"null", "null", false},
		{"2^40 itself", "1099511627776", true},
		{"a normal value", "1900003600", true},
		{"a fractional value", "1900003600.5", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			f.put(storeDoc(withExp(c.raw), fakeAccount("b")), 0o600)
			_, err := Open(context.Background(), WithClock(newClock()))
			if c.ok {
				if err != nil {
					t.Fatalf("exp %s must be accepted: %v", c.raw, err)
				}
				return
			}
			var se *StoreError
			if !errors.As(err, &se) || se.Reason() != ReasonBadExpiry {
				t.Fatalf("exp %s: want %q, got %v", c.raw, ReasonBadExpiry, err)
			}
		})
	}
}
