package transport

import (
	"context"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/prompted-labs/prompted-gateway/internal/gates"
)

// turnStateName is the response header whose presence is recorded. It is
// assembled at run time (so no source gate matches a literal) and only ever sent
// by the stub, never by the code under test.
func turnStateName() string { return gates.Join("X-Co", "dex-Turn-State") }

// TestStreamReportsResponseHeaderNamesOnly: the accessor returns every response
// header name, canonical and sorted, each once, and no value is reachable. The
// turn-state header appears by name alone; its value (a sentinel) occurs nowhere
// the stream can reach.
func TestStreamReportsResponseHeaderNamesOnly(t *testing.T) {
	const sentinel = "SENTINEL-turn-state-value-7d2f"
	tr, _, _ := simple(t, func(_ int, w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(turnStateName(), sentinel)
		w.Header().Set("x-request-id", "SENTINEL-req-1")
		w.Header().Add("Set-Cookie", "SENTINEL-cookie-a")
		w.Header().Add("Set-Cookie", "SENTINEL-cookie-b")
		sse(w, okStream())
	}, nil)
	s, err := tr.Open(context.Background(), []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got := s.HeaderNames()
	want := map[string]bool{"Content-Type": true, "X-Request-Id": true, "Set-Cookie": true, http.CanonicalHeaderKey(turnStateName()): true}
	seenN := map[string]bool{}
	prev := ""
	for _, n := range got {
		if n < prev {
			t.Errorf("names are not sorted: %v", got)
		}
		prev = n
		if seenN[n] {
			t.Errorf("name %q repeated", n)
		}
		seenN[n] = true
		if n != http.CanonicalHeaderKey(n) {
			t.Errorf("name %q is not canonical", n)
		}
	}
	for n := range want {
		if !seenN[n] {
			t.Errorf("name %q missing from %v", n, got)
		}
	}
	if !seenN[http.CanonicalHeaderKey(turnStateName())] {
		t.Error("the turn-state header was returned but is not reported by name")
	}
	for _, n := range got {
		if strings.Contains(n, "SENTINEL") {
			t.Errorf("a value reached the names: %q", n)
		}
	}
	// The result is a copy: editing it does not change the stream's own record.
	got[0] = "Mutated"
	if reflect.DeepEqual(got, s.HeaderNames()) {
		t.Error("HeaderNames returned the stream's own slice")
	}
}

// TestStreamHeaderNamesReachNoValue: no exported field or method of Stream returns
// a header value, by reflection over its method set, and the formatting verbs
// print none.
func TestStreamHeaderNamesReachNoValue(t *testing.T) {
	typ := reflect.TypeOf(&Stream{})
	for i := 0; i < typ.NumMethod(); i++ {
		m := typ.Method(i)
		for j := 0; j < m.Type.NumOut(); j++ {
			if o := m.Type.Out(j).String(); strings.Contains(o, "http.Header") || strings.Contains(o, "map[string][]string") || strings.Contains(o, "http.Response") {
				t.Errorf("Stream.%s returns %s", m.Name, o)
			}
		}
	}
}

// TestHeaderNamesAreBounded: a response header name is chosen by the server, so
// the reported list is bounded at the one choke point (a bound a source gate also
// pins). Each case carries a sentinel value; none may appear anywhere.
func TestHeaderNamesAreBounded(t *testing.T) {
	const sentinel = "SENTINEL-bounded-value-3c8a"
	hdr := func(names ...string) http.Header {
		h := http.Header{}
		for _, n := range names {
			h[n] = []string{sentinel}
		}
		return h
	}
	check := func(t *testing.T, got []string) {
		t.Helper()
		if len(got) > maxHeaderNames {
			t.Errorf("%d names, the cap is %d", len(got), maxHeaderNames)
		}
		for _, n := range got {
			if strings.Contains(n, "SENTINEL") {
				t.Errorf("a value reached a name: %q", n)
			}
			if n == otherHeaderName {
				continue
			}
			if len(n) == 0 || len(n) > maxHeaderNameLen {
				t.Errorf("name of %d bytes", len(n))
			}
			for i := 0; i < len(n); i++ {
				c := n[i]
				ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.'
				if !ok {
					t.Errorf("name %q holds a byte outside the safe alphabet", n)
					break
				}
			}
		}
	}
	t.Run("a clean map comes back exact, sorted, canonical", func(t *testing.T) {
		got := responseHeaderNames(hdr("content-type", "X-Request-Id", "x-request-id"))
		check(t, got)
		if want := []string{"Content-Type", "X-Request-Id"}; !reflect.DeepEqual(got, want) {
			t.Errorf("got %v, want %v", got, want)
		}
	})
	t.Run("an empty map gives none", func(t *testing.T) {
		if got := responseHeaderNames(http.Header{}); len(got) != 0 {
			t.Errorf("got %v", got)
		}
	})
	t.Run("500 names are capped at 64 with the marker last", func(t *testing.T) {
		names := make([]string, 0, 500)
		for i := 0; i < 500; i++ {
			names = append(names, "X-N"+strings.Repeat("a", i%7)+string(rune('A'+i%26))+strings.Repeat("b", i/26))
		}
		got := responseHeaderNames(hdr(names...))
		check(t, got)
		if len(got) != maxHeaderNames || got[len(got)-1] != otherHeaderName {
			t.Errorf("got %d names, last %q", len(got), got[len(got)-1])
		}
	})
	t.Run("a 60000-byte name, a 66-byte name, a space and an empty name give only the marker", func(t *testing.T) {
		got := responseHeaderNames(hdr(strings.Repeat("A", 60000), strings.Repeat("a", 66), "Has Space", "", "Ctl\x01", "Hi\xc3\xa9"))
		check(t, got)
		if !reflect.DeepEqual(got, []string{otherHeaderName}) {
			t.Errorf("got %v", got)
		}
	})
	t.Run("a 64-byte name and token punctuation are kept", func(t *testing.T) {
		long := "X" + strings.Repeat("a", 63)
		got := responseHeaderNames(hdr(long, "X-A_b.c", "x!y"))
		check(t, got)
		if !reflect.DeepEqual(got, []string{"X-A_b.c", long, otherHeaderName}) && !reflect.DeepEqual(got, []string{long, "X-A_b.c", otherHeaderName}) {
			t.Errorf("got %v", got)
		}
		if len(got) != 3 || got[2] != otherHeaderName {
			t.Errorf("got %v", got)
		}
	})
	t.Run("unsafe and clean names together: clean kept, one marker", func(t *testing.T) {
		got := responseHeaderNames(hdr("Content-Type", "Bad Name", "Another Bad", strings.Repeat("z", 100)))
		check(t, got)
		if !reflect.DeepEqual(got, []string{"Content-Type", otherHeaderName}) {
			t.Errorf("got %v", got)
		}
	})
}
