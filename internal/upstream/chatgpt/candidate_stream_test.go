package chatgpt_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prompted-labs/prompted-gateway/internal/upstream"
	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt"
)

// The production path over a reply with no content type.
// The real adapter, the real authorizer and store, and the real transport run behind
// the transport's test seam; the ChatGPT side is a recording round tripper that
// answers 200 with no Content-Type header. Nothing dials (http.DefaultTransport is
// not touched by this path and the package's TestMain refuses every lookup).

// noTypeStub answers every request with a 200 and no Content-Type, serving body.
type noTypeStub struct {
	body string
	mu   sync.Mutex
	seen []recorded
	read *closeCount
}

type closeCount struct {
	io.Reader
	mu     sync.Mutex
	closes int
}

func (c *closeCount) Close() error { c.mu.Lock(); c.closes++; c.mu.Unlock(); return nil }
func (c *closeCount) count() int   { c.mu.Lock(); defer c.mu.Unlock(); return c.closes }

func (s *noTypeStub) RoundTrip(r *http.Request) (*http.Response, error) {
	b, _ := io.ReadAll(r.Body)
	s.mu.Lock()
	s.seen = append(s.seen, recorded{url: r.URL.String(), headers: r.Header.Clone(), body: string(b)})
	s.read = &closeCount{Reader: strings.NewReader(s.body)}
	rc := s.read
	s.mu.Unlock()
	return &http.Response{StatusCode: 200, Header: http.Header{}, Body: rc, Request: r}, nil
}

func (s *noTypeStub) requests() []recorded {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]recorded(nil), s.seen...)
}

// openNoType opens the adapter once against a no-content-type reply and returns the
// error, the stub and everything the adapter logged at DEBUG.
func openNoType(t *testing.T, body string) (error, *noTypeStub, string) {
	t.Helper()
	useStore(t, fakeToken("nt", time.Now().Add(2*time.Hour)), "acct-nt-0000-sentinel")
	stub := &noTypeStub{body: body}
	chatgpt.SetSeamForTest(t, stub)
	var logs bytes.Buffer
	lg := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	ad, err := chatgpt.New(context.Background(), chatgpt.Config{Version: "test", Logger: lg})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	_, err = ad.Open(context.Background(), basicRequest())
	return err, stub, logs.String()
}

// A reply with no content type reaches the adapter through the production transport:
// one request is sent, whatever the reply, and it is the same request every time (the
// reply never changes what is sent); the body is closed once; the adapter answers a
// typed error that is one row of the closed table (the transport refuses some
// bodies, the decoder refuses the rest as a stream with no terminal event), so
// nothing of the body reaches the client, the error or the logs. Which bodies the
// transport opens and which it refuses is proved in the transport package
// (candidate_stream_test.go there); this proves the same replies are safe end to end.
func TestCandidateStreamThroughTheProductionPath(t *testing.T) {
	const marker = "SENTINEL-nt-body-3c9e"
	cases := []struct {
		name string
		body string
	}{
		{"an event stream", ": " + marker + "\n\nevent: response.created\ndata: {}\n\n"},
		{"a comment line then silence", ": keepalive\n"},
		{"json", `{"detail":"` + marker + `"}`},
		{"html", "<html>" + marker + "</html>"},
		{"binary", "\x00\x01" + marker},
		{"an empty body", ""},
	}
	var wantReq string
	rows := map[string]bool{}
	for _, r := range upstream.MessageRows() {
		rows[r.Text] = true
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err, stub, logs := openNoType(t, c.body)
			var ue *upstream.Error
			if !errors.As(err, &ue) {
				t.Fatalf("error %T %v, want the adapter's typed error", err, err)
			}
			if !rows[ue.Msg] {
				t.Errorf("the error text %q is not a table row", ue.Msg)
			}
			if ue.NotSent {
				t.Error("a request was sent, so the failure is not marked not sent")
			}
			if n := len(stub.requests()); n != 1 {
				t.Fatalf("%d requests reached the host, want 1", n)
			}
			if r := stub.requests()[0]; wantReq == "" {
				wantReq = r.body + "|" + r.url
			} else if r.body+"|"+r.url != wantReq {
				t.Errorf("the request depends on the reply")
			}
			if stub.read.count() != 1 {
				t.Errorf("the reply body was closed %d times, want once", stub.read.count())
			}
			out := ue.Msg + "|" + string(ue.Class) + "|" + err.Error() + "|" + logs
			for _, frag := range []string{marker, "SENTINEL", "<html>", "detail"} {
				if strings.Contains(out, frag) {
					t.Errorf("a fragment of the reply body (%q) reached the client error or the logs", frag)
				}
			}
		})
	}
}
