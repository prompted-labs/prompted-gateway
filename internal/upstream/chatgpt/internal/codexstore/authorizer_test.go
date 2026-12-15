package codexstore

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// Host pin table: each failing condition refuses with the sentinel and sets no header.
func TestAuthorizerRefusals(t *testing.T) {
	f := newFixture(t)
	tok, acct := fakeToken("az", inFuture(time.Hour)), fakeAccount("az")
	f.put(storeDoc(tok, acct), 0o600)
	s, _ := openFixture(t)

	mk := func(raw string) *http.Request {
		r := newReq(t)
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		r.URL = u
		return r
	}
	cases := []struct {
		name string
		req  func() *http.Request
	}{
		{"nil URL", func() *http.Request { r := newReq(t); r.URL = nil; return r }},
		{"explicit port", func() *http.Request { return mk("https://chatgpt.com:443/backend-api/codex/responses") }},
		{"subdomain", func() *http.Request { return mk("https://www.chatgpt.com/backend-api/codex/responses") }},
		{"other host", func() *http.Request { return mk("https://example.invalid/backend-api/codex/responses") }},
		{"suffix host", func() *http.Request { return mk("https://evilchatgpt.com/backend-api/codex/responses") }},
		{"http scheme", func() *http.Request { return mk("http://chatgpt.com/backend-api/codex/responses") }},
		{"upper-case scheme", func() *http.Request {
			r := newReq(t)
			r.URL.Scheme = "HTTPS"
			return r
		}},
		{"case change in host", func() *http.Request {
			r := newReq(t)
			r.URL.Host = "ChatGPT.com"
			return r
		}},
		{"userinfo", func() *http.Request { return mk("https://u:p@chatgpt.com/backend-api/codex/responses") }},
		{"opaque", func() *http.Request {
			r := newReq(t)
			r.URL.Opaque = "//chatgpt.com/backend-api/codex/responses"
			return r
		}},
		{"Host override", func() *http.Request { r := newReq(t); r.Host = "evil.example"; return r }},
		{"Host override with port", func() *http.Request { r := newReq(t); r.Host = "chatgpt.com:443"; return r }},
		{"path outside the prefix", func() *http.Request { return mk("https://chatgpt.com/backend-api/other/responses") }},
		{"prefix without its slash", func() *http.Request { return mk("https://chatgpt.com/backend-api/codex") }},
		{"sibling of the prefix", func() *http.Request { return mk("https://chatgpt.com/backend-api/codexx/responses") }},
		{"root path", func() *http.Request { return mk("https://chatgpt.com/") }},
		{"dot-dot segment", func() *http.Request { return mk("https://chatgpt.com/backend-api/codex/../other") }},
		{"encoded dot-dot", func() *http.Request { return mk("https://chatgpt.com/backend-api/codex/%2e%2e/other") }},
		{"pre-set credential header", func() *http.Request { r := newReq(t); r.Header.Set(authName(), "x"); return r }},
		{"pre-set account header", func() *http.Request { r := newReq(t); r.Header.Set(accountName(), "x"); return r }},
		{"pre-set under a non-canonical key", func() *http.Request {
			r := newReq(t)
			r.Header[strings.ToLower(authName())] = []string{"x"}
			return r
		}},
		{"pre-set with no values", func() *http.Request { r := newReq(t); r.Header[authName()] = nil; return r }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := c.req()
			before := len(r.Header)
			err := s.stamp(r)
			if !errors.Is(err, ErrHostNotPinned) {
				t.Fatalf("got %v, want ErrHostNotPinned", err)
			}
			if len(r.Header) != before {
				t.Errorf("a refused request had headers set: %v", r.Header)
			}
			for _, h := range []string{authName(), accountName()} {
				if v := r.Header.Get(h); v != "" && v != "x" {
					t.Errorf("a credential header was set on a refused request")
				}
			}
			for _, leak := range []string{tok, acct, "chatgpt", "http"} {
				if strings.Contains(err.Error(), leak) {
					t.Errorf("error text %q carries %q", err.Error(), leak)
				}
			}
		})
	}
}

func TestAuthorizerSuccessAndFreshHeaders(t *testing.T) {
	f := newFixture(t)
	tok, acct := fakeToken("ok", inFuture(time.Hour)), fakeAccount("ok")
	f.put(storeDoc(tok, acct), 0o600)
	s, _ := openFixture(t)

	r := newReq(t)
	r.Host = "chatgpt.com" // an explicit, equal Host is accepted
	if err := s.stamp(r); err != nil {
		t.Fatal(err)
	}
	if r.Header.Get(authName()) != bearer(tok) || r.Header.Get(accountName()) != acct {
		t.Error("the headers are not the held pair")
	}
	if len(r.Header) != 2 {
		t.Errorf("the authorizer set %d headers, want exactly 2: %v", len(r.Header), r.Header)
	}

	// a nil header map is fine
	r2 := newReq(t)
	r2.Header = nil
	if err := s.stamp(r2); err != nil || r2.Header.Get(authName()) == "" {
		t.Fatalf("nil header map: %v", err)
	}

	// applying it twice to one request is the pre-set defect, not an overwrite
	if err := s.stamp(r); !errors.Is(err, ErrHostNotPinned) {
		t.Errorf("second Authorize on the same request: %v", err)
	}
}

// The authorizer is applied per attempt, including the retry after a re-read.
func TestAuthorizerRunsOnEveryAttempt(t *testing.T) {
	f := newFixture(t)
	oldTok, newTok := fakeToken("pa1", inFuture(time.Hour)), fakeToken("pa2", inFuture(time.Hour))
	f.put(storeDoc(oldTok, fakeAccount("p")), 0o600)
	s, _ := openFixture(t)

	t.Run("the retry carries the new token", func(t *testing.T) {
		st := &stub{reply: func(n int, r *http.Request) int {
			if n == 1 {
				f.put(storeDoc(newTok, fakeAccount("p")), 0o600)
				return 401
			}
			return 200
		}}
		if _, err := s.Do(context.Background(), buildReq(t), st.send); err != nil {
			t.Fatal(err)
		}
		got := st.requests()
		if len(got) != 2 || got[1].auth != bearer(newTok) {
			t.Errorf("requests = %+v", got)
		}
	})

	t.Run("a retry that fails the pin is refused and sent nowhere", func(t *testing.T) {
		f.put(storeDoc(oldTok, fakeAccount("p")), 0o600)
		s2, clk := openFixture(t)
		clk.advance(0)
		calls := 0
		build := func() (*http.Request, error) {
			calls++
			r := newReq(t)
			if calls == 2 {
				r.Host = "evil.example" // the second attempt's request is wrong
			}
			return r, nil
		}
		st := &stub{reply: func(n int, r *http.Request) int {
			f.put(storeDoc(newTok, fakeAccount("p")), 0o600)
			return 401
		}}
		_, err := s2.Do(context.Background(), build, st.send)
		if !errors.Is(err, ErrHostNotPinned) {
			t.Fatalf("got %v", err)
		}
		if st.count() != 1 || calls != 2 {
			t.Errorf("sent=%d built=%d: the refused retry must not be sent", st.count(), calls)
		}
	})
}

func TestDoPassesNon401ResponsesAndErrorsThrough(t *testing.T) {
	f := newFixture(t)
	f.put(storeDoc(fakeToken("pass", inFuture(time.Hour)), fakeAccount("p")), 0o600)
	s, _ := openFixture(t)
	for _, code := range []int{200, 400, 403, 429, 500} {
		st := &stub{reply: always(code)}
		resp, err := s.Do(context.Background(), buildReq(t), st.send)
		if err != nil || resp.StatusCode != code || st.count() != 1 {
			t.Errorf("status %d: err=%v count=%d", code, err, st.count())
		}
	}
	sendErr := errors.New("transport failed")
	if _, err := s.Do(context.Background(), buildReq(t), func(*http.Request) (*http.Response, error) { return nil, sendErr }); !errors.Is(err, sendErr) {
		t.Errorf("a transport error must pass through, got %v", err)
	}
	buildErr := errors.New("build failed")
	if _, err := s.Do(context.Background(), func() (*http.Request, error) { return nil, buildErr }, nil); !errors.Is(err, buildErr) {
		t.Errorf("a build error must pass through, got %v", err)
	}
}
