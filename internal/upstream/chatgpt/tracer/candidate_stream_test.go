package tracer_test

import (
	"context"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/tracer"
)

// The runner over replies with no content type. The real transport, authorizer and
// store run behind the recording seam; the seam answers with the Content-Type
// header removed. These prove what the live runner's ping rule stands on: a
// candidate stream with no complete event is an opened step with no events, a
// candidate with an event is an accepted step, a candidate that is not a stream is
// a protocol refusal, and nothing we send depends on any of it.

// noTypeSeam wraps the recording seam and removes the Content-Type of every reply.
type noTypeSeam struct{ inner http.RoundTripper }

func (n noTypeSeam) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := n.inner.RoundTrip(r)
	if resp != nil {
		resp.Header.Del("Content-Type")
	}
	return resp, err
}

// newNoTypeRig is newRigWith over noTypeSeam.
func newNoTypeRig(t *testing.T, script func(n int, s seen) reply) *rig {
	t.Helper()
	token, acct := pinStore(t, "nt", time.Now().Add(time.Hour), true)
	rec := &recorder{reply: script}
	tracer.SetTransportSeam(noTypeSeam{rec})
	t.Cleanup(func() { tracer.SetTransportSeam(nil) })
	store, err := tracer.OpenStore(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	tr, err := tracer.NewTransport(store, "test")
	if err != nil {
		t.Fatal(err)
	}
	r, err := tracer.NewRunner(tracer.Config{Model: "synthetic-model-x1"}, tr)
	if err != nil {
		t.Fatal(err)
	}
	return &rig{rec: rec, runner: r, token: token, acct: acct}
}

func TestCandidateStepShapes(t *testing.T) {
	cases := []struct {
		name      string
		body      string
		accepted  bool
		events    int
		class     string // what the step reports
		protocol  bool
		minEvents bool
	}{
		// a clean end after comment lines is a clean end: the step reports no class and no
		// event, which is why the live runner's rule names the class word itself
		{"a comment line then the end", ": keepalive\n", true, 0, "", false, false},
		{"an event", ev("response.created", `{"type":"response.created"}`), true, 1, "", false, true},
		{"json", `{"detail":"x"}`, false, 0, "upstream_protocol", true, false},
		{"empty", "", false, 0, "upstream_protocol", true, false},
	}
	for _, id := range []tracer.ID{tracer.T1, tracer.T1B} {
		for _, c := range cases {
			t.Run(string(id)+": "+c.name, func(t *testing.T) {
				r := newNoTypeRig(t, func(int, seen) reply { return reply{status: 200, body: c.body} })
				res, err := r.runner.Run(context.Background(), id)
				if err != nil || res == nil || len(res.Steps) != 1 {
					t.Fatalf("run: %v", err)
				}
				sr := res.Steps[0]
				if sr.Accepted != c.accepted {
					t.Errorf("accepted=%v, want %v", sr.Accepted, c.accepted)
				}
				if (len(sr.Events) >= 1) != c.minEvents && c.accepted {
					t.Errorf("%d events", len(sr.Events))
				}
				if !c.accepted && len(sr.Events) != 0 {
					t.Errorf("%d events for a refused step", len(sr.Events))
				}
				if c.events == 0 && len(sr.Events) != 0 {
					t.Errorf("%d events, want none", len(sr.Events))
				}
				if sr.Class != c.class {
					t.Errorf("class %q, want %q", sr.Class, c.class)
				}
				if c.protocol && (sr.Status != 200 || sr.Media != "none") {
					t.Errorf("protocol facts: status %d media %q", sr.Status, sr.Media)
				}
				if strings.Contains(sr.Class, "detail") || strings.Contains(sr.Media, "detail") {
					t.Error("a body byte reached the step record")
				}
			})
		}
	}
}

// TestCandidateReplyDoesNotChangeWhatIsSent: the whole 14-request run, and both ping
// bodies, are the same bytes with the same headers whether the reply declares an event
// stream or declares nothing. (The digest and body tests pin the bytes themselves;
// this ties them to the reply handling.)
func TestCandidateReplyDoesNotChangeWhatIsSent(t *testing.T) {
	plain := newRig(t, true, scripted)
	if _, err := plain.runner.RunAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	pa, err := plain.runner.Run(context.Background(), tracer.T1)
	if err != nil || !pa.Steps[0].Accepted {
		t.Fatalf("ping A: %v", err)
	}
	if _, err := plain.runner.Run(context.Background(), tracer.T1B); err != nil {
		t.Fatal(err)
	}
	want := plain.rec.requests()

	cand := newNoTypeRig(t, scripted)
	res, err := cand.runner.RunAll(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range res {
		for _, sr := range r.Steps {
			if !sr.Accepted || len(sr.Events) == 0 {
				t.Fatalf("step %s: accepted=%v events=%d: a no-content-type stream was not accepted", sr.Label, sr.Accepted, len(sr.Events))
			}
		}
	}
	for _, id := range []tracer.ID{tracer.T1, tracer.T1B} {
		if _, err := cand.runner.Run(context.Background(), id); err != nil {
			t.Fatal(err)
		}
	}
	got := cand.rec.requests()
	if len(got) != len(want) || len(got) != 14+2 {
		t.Fatalf("%d and %d requests, want %d each", len(got), len(want), 14+2)
	}
	for i := range got {
		if got[i].method != want[i].method || got[i].scheme != want[i].scheme || got[i].host != want[i].host || got[i].path != want[i].path ||
			string(got[i].body) != string(want[i].body) {
			t.Errorf("request %d differs in line or body", i+1)
		}
		g, w := got[i].headers.Clone(), want[i].headers.Clone()
		for _, h := range []http.Header{g, w} {
			h.Del(authName()) // the two stores hold different synthetic credentials
			h.Del(accountName())
		}
		if !reflect.DeepEqual(g, w) {
			t.Errorf("request %d differs in headers", i+1)
		}
	}
}
