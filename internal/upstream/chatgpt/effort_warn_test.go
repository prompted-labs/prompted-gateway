package chatgpt_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/prompted-labs/prompted-gateway/internal/observability/obstest"
)

// TestUnknownEffortWarning: a reasoning effort word the translator does not
// know is sent as medium and written once as a warn_unknown_effort record that
// carries the word and the request's id. A known word, an absent effort, a
// budget that decides the level, and a request without thinking write none.
func TestUnknownEffortWarning(t *testing.T) {
	adaptive := `,"thinking":{"type":"adaptive"}`
	cases := []struct {
		name     string
		extra    string
		wantWarn bool
		wantSent string // effort in the request body; "" = no reasoning
	}{
		{"unknown word", adaptive + `,"output_config":{"effort":"bogus"}`, true, "medium"},
		{"low", adaptive + `,"output_config":{"effort":"low"}`, false, "low"},
		{"medium", adaptive + `,"output_config":{"effort":"medium"}`, false, "medium"},
		{"high", adaptive + `,"output_config":{"effort":"high"}`, false, "high"},
		{"xhigh", adaptive + `,"output_config":{"effort":"xhigh"}`, false, "xhigh"},
		{"max", adaptive + `,"output_config":{"effort":"max"}`, false, "max"},
		{"absent", adaptive, false, "medium"},
		{"unknown word, budget decides", `,"thinking":{"type":"enabled","budget_tokens":2048},"output_config":{"effort":"bogus"}`, false, "low"},
		{"unknown word, no thinking", `,"output_config":{"effort":"bogus"}`, false, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			useStore(t, fakeToken("effortwarn", time.Now().Add(2*time.Hour)), "")
			logs := &syncBuf{}
			ch := newChainLogged(t, recordingLogger(logs))
			if rec := ch.postJSON("/v1/messages", msg(c.extra, "")); rec.Code != http.StatusOK {
				t.Fatalf("%d %s", rec.Code, rec.Body)
			}
			body := ch.hostBody(t)
			want := `"reasoning":{"effort":"` + c.wantSent + `"`
			if (c.wantSent != "") != strings.Contains(body, want) {
				t.Errorf("body %s, want it to carry %q: %v", body, want, c.wantSent != "")
			}
			warns := obstest.Events(logs.String(), "warn_unknown_effort")
			if !c.wantWarn {
				if len(warns) != 0 {
					t.Errorf("unexpected warning: %v", warns)
				}
				return
			}
			reqs := obstest.Events(logs.String(), "request")
			if len(warns) != 1 || len(reqs) != 1 {
				t.Fatalf("warnings %v, requests %v", warns, reqs)
			}
			w := warns[0]
			if w.Val("level") != "WARN" || w.Val("requested_effort") != "bogus" || w.Val("effort_sent") != "medium" ||
				w.Val("log_schema") != "1" || w.Val("request_id") == "" || w.Val("request_id") != reqs[0].Val("request_id") {
				t.Errorf("record %v", w)
			}
		})
	}
}
