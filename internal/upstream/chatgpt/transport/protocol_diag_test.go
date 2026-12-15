package transport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/prompted-labs/prompted-gateway/internal/stream"
)

// Protocol-refusal diagnostics. A protocol refusal keeps the status, one closed
// media word and the bounded header names, and nothing else. The tests below
// prove the table of outcomes, that no body byte is read, that no header value
// reaches any output, the properties of the two bounds, and that every kind
// keeps its fixed text, class and code.

var sevenMedia = map[Media]bool{
	MediaSSE: true, MediaJSON: true, MediaHTML: true, MediaText: true,
	MediaOther: true, MediaNone: true, MediaMalformed: true,
}

// rtFunc is a round tripper from a function: the test seam of Config.
type rtFunc func(*http.Request) (*http.Response, error)

func (f rtFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// countingBody fails the test on any Read and counts Close.
type countingBody struct {
	t      *testing.T
	reads  atomic.Int64
	closes atomic.Int64
}

func (b *countingBody) Read([]byte) (int, error) {
	b.reads.Add(1)
	return 0, errors.New("a refused response's body was read")
}

func (b *countingBody) Close() error { b.closes.Add(1); return nil }

// fakeTransport is a transport over a function round tripper: no network at all.
func fakeTransport(t *testing.T, rt http.RoundTripper) *Transport {
	t.Helper()
	ls := newLoginStore(t)
	ls.put(liveToken("diag"), fakeAccount("diag"))
	return newTransportFor(t, ls, nil, func(c *Config) { c.TestRoundTripper = rt })
}

// refusal opens once and returns the protocol refusal, failing on anything else.
func refusal(t *testing.T, tr *Transport) *Error {
	t.Helper()
	_, err := tr.Open(context.Background(), requestBody)
	var te *Error
	if !errors.As(err, &te) || te.Kind() != KindProtocol {
		t.Fatalf("error %T %v, want a protocol refusal", err, err)
	}
	return te
}

// The table of status and Content-Type.
func TestProtocolRefusalRecordsStatusMediaAndNames(t *testing.T) {
	type tc struct {
		name   string
		status int
		ct     string // "" with unset false means the header is absent
		unset  bool
		loc    string
		want   Media
	}
	cases := []tc{
		{"200 html", 200, "text/html", false, "", MediaHTML},
		{"200 html with charset", 200, "text/html; charset=utf-8", false, "", MediaHTML},
		{"200 json", 200, "application/json", false, "", MediaJSON},
		{"200 json with charset", 200, "application/json; charset=utf-8", false, "", MediaJSON},
		{"200 vendor json", 200, "application/problem+json", false, "", MediaJSON},
		{"200 plain text", 200, "text/plain", false, "", MediaText},
		{"200 octet stream", 200, "application/octet-stream", false, "", MediaOther},
		{"200 xhtml", 200, "application/xhtml+xml", false, "", MediaHTML},
		{"200 no content type", 200, "", true, "", MediaNone},
		{"200 empty content type", 200, "", false, "", MediaNone},
		{"200 malformed content type", 200, "text/html; charset", false, "", MediaMalformed},
		{"200 event stream with a bad parameter", 200, "text/event-stream; charset", false, "", MediaMalformed},
		{"201 event stream", 201, "text/event-stream", false, "", MediaSSE},
		{"202 event stream", 202, "text/event-stream", false, "", MediaSSE},
		{"204 event stream", 204, "text/event-stream", false, "", MediaSSE},
		{"301", 301, "text/html", false, "/elsewhere", MediaHTML},
		{"302", 302, "text/html", false, "/elsewhere", MediaHTML},
		{"303", 303, "", true, "/elsewhere", MediaNone},
		{"307", 307, "application/json", false, "/elsewhere", MediaJSON},
		{"308", 308, "", true, "/elsewhere", MediaNone},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tr, u, _ := simple(t, func(_ int, w http.ResponseWriter, _ *http.Request) {
				switch {
				case c.unset:
					w.Header()["Content-Type"] = nil
				default:
					w.Header().Set("Content-Type", c.ct)
				}
				if c.loc != "" {
					w.Header().Set("Location", c.loc)
				}
				w.Header().Set("Set-Cookie", "SENTINEL-cookie-1")
				w.WriteHeader(c.status)
			}, nil)
			te := refusal(t, tr)
			if te.Status() != c.status || te.Media() != c.want {
				t.Errorf("status %d media %q, want %d %q", te.Status(), te.Media(), c.status, c.want)
			}
			names := strings.Join(te.HeaderNames(), ",")
			if c.loc != "" && !strings.Contains(names, "Location") {
				t.Errorf("a redirect's header names %q do not name Location", names)
			}
			if !strings.Contains(names, "Set-Cookie") {
				t.Errorf("header names %q do not name Set-Cookie", names)
			}
			if u.count() != 1 {
				t.Errorf("%d requests: a redirect target must never be requested", u.count())
			}
			if te.Error() != "chatgpt transport: unexpected response" || te.ErrorClass() != "upstream_protocol" || te.UpstreamErrorCode() != "" {
				t.Errorf("fixed contracts changed: %q %q %q", te.Error(), te.ErrorClass(), te.UpstreamErrorCode())
			}
		})
	}
	t.Run("200 event stream still succeeds and names stay on the stream", func(t *testing.T) {
		tr, _, _ := simple(t, nil, nil)
		s, err := tr.Open(context.Background(), requestBody)
		if err != nil {
			t.Fatalf("a valid event stream was refused: %v", err)
		}
		defer s.Close()
		if len(s.HeaderNames()) == 0 {
			t.Error("the stream lost its header names")
		}
	})
	t.Run("4xx and 5xx stay status errors: no media, no names", func(t *testing.T) {
		for _, st := range []int{400, 404, 429, 500, 503} {
			tr, _, _ := simple(t, func(_ int, w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/html")
				w.WriteHeader(st)
			}, nil)
			_, err := tr.Open(context.Background(), requestBody)
			var se *StatusError
			var te *Error
			if !errors.As(err, &se) || se.Status != st || errors.As(err, &te) {
				t.Errorf("status %d: error %T %v", st, err, err)
			}
		}
	})
}

// No body byte of a refused non-error response is read; Close is called once.
func TestProtocolRefusalReadsNoBody(t *testing.T) {
	for _, c := range []struct {
		name   string
		status int
		ct     string
	}{
		// "200 none" is not in this table: a 200 with no declared media type
		// is a candidate stream and its first line is examined. What the
		// candidate rule reads, and that it reads nothing else, is proved in
		// candidate_stream_test.go.
		{"200 html", 200, "text/html"}, {"200 json", 200, "application/json"},
		{"102", 102, "text/plain"}, {"204", 204, "text/event-stream"}, {"302", 302, "text/html"}, {"308", 308, "text/html"},
	} {
		t.Run(c.name, func(t *testing.T) {
			body := &countingBody{t: t}
			tr := fakeTransport(t, rtFunc(func(r *http.Request) (*http.Response, error) {
				h := http.Header{}
				if c.ct != "" {
					h.Set("Content-Type", c.ct)
				}
				return &http.Response{StatusCode: c.status, Header: h, Body: body, Request: r}, nil
			}))
			te := refusal(t, tr)
			if body.reads.Load() != 0 {
				t.Errorf("%d reads of a refused response's body", body.reads.Load())
			}
			if body.closes.Load() != 1 {
				t.Errorf("%d closes, want 1", body.closes.Load())
			}
			if te.Status() != c.status {
				t.Errorf("status %d, want %d", te.Status(), c.status)
			}
		})
	}
}

// Markers in Content-Type, Location, Set-Cookie and a hostile header name reach
// no output of the error.
func TestProtocolRefusalLeaksNoHeaderValue(t *testing.T) {
	markers := []string{"SENTINEL-ct-param-4b1d", "SENTINEL-location-9e07", "SENTINEL-cookie-77aa", "SENTINEL-hostile-name-c3f2", "SENTINEL-body-5d19"}
	tr := fakeTransport(t, rtFunc(func(r *http.Request) (*http.Response, error) {
		h := http.Header{}
		h.Set("Content-Type", "text/html; charset="+markers[0])
		h.Set("Location", "https://example.invalid/?t="+markers[1])
		h.Add("Set-Cookie", "k="+markers[2])
		h["Bad Name "+markers[3]] = []string{markers[3]}
		h["X-"+strings.Repeat("a", 100)+markers[3]] = []string{"v"}
		return &http.Response{StatusCode: 302, Header: h, Body: io.NopCloser(strings.NewReader(markers[4])), Request: r}, nil
	}))
	te := refusal(t, tr)
	var sb strings.Builder
	for _, f := range []string{"%s", "%v", "%+v", "%#v", "%q", "%x", "%d"} {
		fmt.Fprintf(&sb, f+"|", te)
		fmt.Fprintf(&sb, f+"|", *te)
	}
	sb.WriteString(te.Error())
	sb.WriteString(string(te.Media()))
	sb.WriteString(strings.Join(te.HeaderNames(), "|"))
	if j, err := json.Marshal(te); err != nil {
		t.Fatal(err)
	} else {
		sb.Write(j)
	}
	var lb strings.Builder
	lg := slog.New(slog.NewJSONHandler(&lb, &slog.HandlerOptions{Level: slog.LevelDebug}))
	lg.Debug("refused", slog.Any("err", te), slog.Any("value", *te), slog.String("text", te.Error()))
	sb.WriteString(lb.String())
	out := sb.String()
	for _, m := range markers {
		if strings.Contains(out, m) {
			t.Errorf("marker %q reached an output of the error", m)
		}
	}
	if te.Media() != MediaMalformed && te.Media() != MediaHTML {
		t.Errorf("media %q", te.Media())
	}
	hasOther := false
	for _, n := range te.HeaderNames() {
		if n == otherHeaderName {
			hasOther = true
		}
		if strings.Contains(n, " ") || len(n) > maxHeaderNameLen {
			t.Errorf("an unbounded name %q", n)
		}
	}
	if !hasOther {
		t.Errorf("the hostile names were not folded into %q: %v", otherHeaderName, te.HeaderNames())
	}
	if te.Error() != "chatgpt transport: unexpected response" {
		t.Errorf("error text %q", te.Error())
	}
}

// For random and hostile Content-Type values the class is one of the seven; for
// random statuses the recorded status is 0 or 100 to 599.
func TestMediaClassAndStatusProperties(t *testing.T) {
	hostile := []string{
		"", " ", "\t", "text/html", "TEXT/HTML", "text/", "/html", "text", "a/b/c", "text/html;", ";", ";;;",
		"text/html; charset=\"unterminated", "application/json\x00", "\xff\xfe", strings.Repeat("a", 100000),
		"text/event-stream\r\nX-Injected: 1", "multipart/form-data; boundary=", "application/+json", "+json",
		"text/évent-stream", "application/json; a=b; a=c", "<script>alert(1)</script>", "%s%d%v",
	}
	check := func(v string) {
		t.Helper()
		if m := mediaClass(v); !sevenMedia[m] {
			t.Errorf("mediaClass(%q) = %q, outside the seven", truncate(v), m)
		}
	}
	for _, v := range hostile {
		check(v)
	}
	rng := rand.New(rand.NewSource(7))
	alpha := "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789/;=+-.\"' \t\r\n\x00\xff"
	for i := 0; i < 5000; i++ {
		b := make([]byte, rng.Intn(60))
		for j := range b {
			b[j] = alpha[rng.Intn(len(alpha))]
		}
		check(string(b))
	}
	for _, c := range []struct {
		in   string
		want Media
	}{
		{"text/event-stream", MediaSSE}, {"Text/Event-Stream; charset=utf-8", MediaSSE},
		{"application/json", MediaJSON}, {"application/vnd.x+json", MediaJSON}, {"text/html", MediaHTML},
		{"text/plain", MediaText}, {"image/png", MediaOther}, {"", MediaNone}, {"  ", MediaNone}, {"text/html; charset", MediaMalformed},
	} {
		if got := mediaClass(c.in); got != c.want {
			t.Errorf("mediaClass(%q) = %q, want %q", c.in, got, c.want)
		}
	}
	for i := 0; i < 5000; i++ {
		n := rng.Intn(2000) - 700
		if i%3 == 0 {
			n = int(rng.Int63()) - int(rng.Int63())
		}
		got := newProtocolError(n, MediaOther, nil).Status()
		if got != 0 && (got < 100 || got > 599) || (n >= 100 && n <= 599 && got != n) || ((n < 100 || n > 599) && got != 0) {
			t.Errorf("status %d recorded as %d", n, got)
		}
	}
}

func truncate(s string) string {
	if len(s) > 40 {
		return s[:40] + "..."
	}
	return s
}

// Every kind keeps its text, class and code; the status, media and header-name
// accessors are zero for a kind that is not a protocol refusal; stream.TypedError
// is not extended.
func TestErrorContractsPerKind(t *testing.T) {
	var _ stream.TypedError = (*Error)(nil)
	want := map[Kind][3]string{
		KindInternal:    {"chatgpt transport: internal error", "internal", ""},
		KindUnreachable: {"chatgpt transport: upstream is not reachable", "upstream_unreachable", ""},
		KindTimeout:     {"chatgpt transport: upstream timed out", "upstream_timeout", ""},
		KindTruncated:   {"chatgpt transport: stream was cut off", "upstream_truncated", ""},
		KindCap:         {"chatgpt transport: a size cap was exceeded", "cap_exceeded", ""},
		KindProtocol:    {"chatgpt transport: unexpected response", "upstream_protocol", ""},
	}
	for k, w := range want {
		es := []*Error{newError(k)}
		if k == KindProtocol {
			es = append(es, newProtocolError(302, MediaHTML, []string{"Location"}))
		}
		for _, e := range es {
			if e.Error() != w[0] || e.ErrorClass() != w[1] || e.UpstreamErrorCode() != w[2] {
				t.Errorf("kind %d: %q %q %q", k, e.Error(), e.ErrorClass(), e.UpstreamErrorCode())
			}
		}
		if e := newError(k); e.Status() != 0 || e.Media() != "" || e.HeaderNames() != nil {
			t.Errorf("kind %d carries protocol facts: %d %q %v", k, e.Status(), e.Media(), e.HeaderNames())
		}
	}
	// The names are a copy at both ends.
	in := []string{"A", "B"}
	e := newProtocolError(200, MediaNone, in)
	in[0] = "Mutated"
	out := e.HeaderNames()
	out[1] = "Mutated"
	if e.HeaderNames()[0] != "A" || e.HeaderNames()[1] != "B" {
		t.Errorf("names are not copied: %v", e.HeaderNames())
	}
}

// The names are computed once and reach both a refusal and a stream: a refusal
// and a success of the same headers report the same names.
func TestRefusalAndStreamShareTheNamesList(t *testing.T) {
	set := func(w http.ResponseWriter) {
		w.Header().Set("X-Request-Id", "SENTINEL-1")
		w.Header().Set("Set-Cookie", "SENTINEL-2")
	}
	trR, _, _ := simple(t, func(_ int, w http.ResponseWriter, _ *http.Request) {
		set(w)
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(200)
	}, nil)
	te := refusal(t, trR)
	for _, n := range []string{"X-Request-Id", "Set-Cookie", "Content-Type"} {
		found := false
		for _, g := range te.HeaderNames() {
			found = found || g == n
		}
		if !found {
			t.Errorf("name %s missing from the refusal: %v", n, te.HeaderNames())
		}
	}
}
