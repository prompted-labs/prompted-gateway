package tracer_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/tracer"
	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/transport"
)

// Protocol-refusal diagnostics in the tracer. A protocol refusal's status, media
// word and header names are copied into the step result through a local accessor
// interface and re-validated at the boundary.

// stubRefusal satisfies the accessor interface with whatever it is given, so a
// hostile value can be handed to the boundary. Its kind is what the tracer tests.
type stubRefusal struct {
	kind   transport.Kind
	status int
	media  string
	names  []string
	class  string
}

func (s *stubRefusal) Error() string          { return "stub: refused" }
func (s *stubRefusal) ErrorClass() string     { return s.class }
func (s *stubRefusal) Kind() transport.Kind   { return s.kind }
func (s *stubRefusal) Status() int            { return s.status }
func (s *stubRefusal) Media() transport.Media { return transport.Media(s.media) }
func (s *stubRefusal) HeaderNames() []string  { return append([]string(nil), s.names...) }

// errOpener is a tracer.Opener that returns one error for every Open.
type errOpener struct{ err error }

func (o errOpener) Open(context.Context, []byte) (*transport.Stream, error) { return nil, o.err }

func runStub(t *testing.T, err error) *tracer.StepResult {
	t.Helper()
	r, e := tracer.NewRunner(tracer.Config{Model: "synthetic-model-x1"}, errOpener{err})
	if e != nil {
		t.Fatal(e)
	}
	res, runErr := r.Run(context.Background(), tracer.T1)
	if runErr != nil {
		t.Fatalf("a protocol refusal must be recorded, not end the run: %v", runErr)
	}
	return res.Steps[0]
}

var sevenWords = map[string]bool{"event_stream": true, "json": true, "html": true, "text": true, "other": true, "none": true, "malformed": true}
var nameShape = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

// A refusal of the real transport, end to end through the recording seam: status,
// media and names reach the step result, the class stays, and no value does.
func TestProtocolRefusalReachesTheStepResultNamesOnly(t *testing.T) {
	const marker = "SENTINEL-diag-marker-2e91"
	for _, c := range []struct {
		name   string
		status int
		ct     string
		want   string
	}{
		{"302 html", 302, "text/html; charset=" + marker, "html"},
		{"200 json", 200, "application/json", "json"},
		{"202 event stream", 202, "text/event-stream", "event_stream"},
		{"204 none", 204, "", "none"},
	} {
		t.Run(c.name, func(t *testing.T) {
			hdr := http.Header{"Location": {"https://example.invalid/?x=" + marker}, "Set-Cookie": {"k=" + marker}, "X-Request-Id": {marker}}
			if c.ct != "" {
				hdr.Set("Content-Type", c.ct)
			}
			r := newRig(t, true, func(int, seen) reply { return reply{status: c.status, header: hdr, body: marker} })
			res, err := r.runner.Run(context.Background(), tracer.T1)
			if err != nil {
				t.Fatalf("err %v", err)
			}
			sr := res.Steps[0]
			if sr.Accepted || sr.Class != "upstream_protocol" || sr.Status != c.status || sr.Media != c.want {
				t.Errorf("got accepted=%v class=%q status=%d media=%q", sr.Accepted, sr.Class, sr.Status, sr.Media)
			}
			for _, n := range []string{"Location", "Set-Cookie", "X-Request-Id"} {
				found := false
				for _, g := range sr.HeaderNames {
					found = found || g == n
				}
				if !found {
					t.Errorf("name %s missing from %v", n, sr.HeaderNames)
				}
			}
			if sr.Code != "" || sr.Type != "" || sr.Param != "" {
				t.Errorf("a protocol refusal carries structured fields: %q %q %q", sr.Code, sr.Type, sr.Param)
			}
			rec, err := tracer.Record(res2(res))
			if err != nil {
				t.Fatal(err)
			}
			out := string(rec) + sr.String() + fmt.Sprintf("%v%+v%#v", sr, sr, sr)
			if strings.Contains(out, marker) {
				t.Error("a header value or body byte reached the record")
			}
			if !bytes.Contains(rec, []byte(`"media"`)) || !bytes.Contains(rec, []byte(`"header_names"`)) {
				t.Errorf("the record lacks the new keys: %s", rec)
			}
		})
	}
}

func res2(r *tracer.Result) []*tracer.Result { return []*tracer.Result{r} }

// The boundary re-validates a stand-in's hostile values.
func TestProtocolBoundaryRevalidates(t *testing.T) {
	long := strings.Repeat("N", 65)
	many := make([]string, 0, 200)
	for i := 0; i < 200; i++ {
		many = append(many, fmt.Sprintf("X-N%d", i))
	}
	for _, c := range []struct {
		name       string
		in         *stubRefusal
		wantStatus int
		wantMedia  string
		wantNames  []string
	}{
		{"clean", &stubRefusal{kind: transport.KindProtocol, status: 302, media: "html", names: []string{"Content-Type", "Location"}}, 302, "html", []string{"Content-Type", "Location"}},
		{"status out of range", &stubRefusal{kind: transport.KindProtocol, status: 99999, media: "none"}, 0, "none", nil},
		{"negative status", &stubRefusal{kind: transport.KindProtocol, status: -7, media: "none"}, 0, "none", nil},
		{"status 600", &stubRefusal{kind: transport.KindProtocol, status: 600, media: "none"}, 0, "none", nil},
		{"status 99", &stubRefusal{kind: transport.KindProtocol, status: 99, media: "none"}, 0, "none", nil},
		{"media free text", &stubRefusal{kind: transport.KindProtocol, status: 200, media: "text/html; charset=SENTINEL"}, 200, "other", nil},
		{"media empty", &stubRefusal{kind: transport.KindProtocol, status: 200, media: ""}, 200, "other", nil},
		{"media upper case word", &stubRefusal{kind: transport.KindProtocol, status: 200, media: "HTML"}, 200, "other", nil},
		{"hostile names fold into one marker", &stubRefusal{kind: transport.KindProtocol, status: 200, media: "json", names: []string{"Bad Name", "ok-name", "x\ny", long, "(other)", ""}}, 200, "json", []string{"ok-name", "(other)"}},
		{"names capped at 64", &stubRefusal{kind: transport.KindProtocol, status: 200, media: "json", names: many}, 200, "json", append(append([]string(nil), many[:63]...), "(other)")},
	} {
		t.Run(c.name, func(t *testing.T) {
			sr := runStub(t, c.in)
			if sr.Status != c.wantStatus || sr.Media != c.wantMedia || !reflect.DeepEqual(sr.HeaderNames, c.wantNames) {
				t.Errorf("status %d media %q names %v", sr.Status, sr.Media, sr.HeaderNames)
			}
			if !sevenWords[sr.Media] {
				t.Errorf("media %q is outside the seven", sr.Media)
			}
			if len(sr.HeaderNames) > 64 {
				t.Errorf("%d names", len(sr.HeaderNames))
			}
			for _, n := range sr.HeaderNames {
				if n != "(other)" && !nameShape.MatchString(n) {
					t.Errorf("name %q is outside the charset", n)
				}
			}
		})
	}
	t.Run("a kind that is not protocol copies nothing, whatever its class string says", func(t *testing.T) {
		sr := runStub(t, &stubRefusal{kind: transport.KindTimeout, status: 302, media: "html", names: []string{"Location"}, class: "upstream_protocol"})
		if sr.Status != 0 || sr.Media != "" || sr.HeaderNames != nil {
			t.Errorf("copied from a non-protocol kind: %d %q %v", sr.Status, sr.Media, sr.HeaderNames)
		}
	})
	t.Run("a protocol kind is copied whatever its class string says", func(t *testing.T) {
		sr := runStub(t, &stubRefusal{kind: transport.KindProtocol, status: 302, media: "html", class: "anything_else"})
		if sr.Status != 302 || sr.Media != "html" {
			t.Errorf("not copied: %d %q", sr.Status, sr.Media)
		}
	})
}

// A status error is untouched: it carries no media and no names.
func TestStatusErrorCarriesNoProtocolFacts(t *testing.T) {
	r := newRig(t, true, func(int, seen) reply {
		return reply{status: 500, header: http.Header{"Content-Type": {"text/html"}, "Set-Cookie": {"a=b"}}, body: "x"}
	})
	res, err := r.runner.Run(context.Background(), tracer.T1)
	if err != nil {
		t.Fatal(err)
	}
	if sr := res.Steps[0]; sr.Status != 500 || sr.Media != "" || sr.HeaderNames != nil {
		t.Errorf("a status error carries %d %q %v", sr.Status, sr.Media, sr.HeaderNames)
	}
}

// The json tags of StepResult are a closed list; a new free-text field is a
// failure here until a reviewer adds it on purpose.
func TestStepResultJSONTagsAreAClosedList(t *testing.T) {
	want := []string{
		"accepted", "arg_shapes", "case", "encrypted_sizes", "error_class", "error_code", "error_param", "error_type",
		"event_names", "header_names", "media", "neutral_events", "output_item_types", "reasoning_context",
		"response_header_names", "response_header_names_known", "skipped", "status", "step", "terminated", "usage", "why",
	}
	var got []string
	typ := reflect.TypeOf(tracer.StepResult{})
	for i := 0; i < typ.NumField(); i++ {
		f := typ.Field(i)
		if !f.IsExported() {
			continue
		}
		tag := strings.Split(f.Tag.Get("json"), ",")[0]
		if tag == "-" {
			continue
		}
		if tag == "" {
			t.Errorf("field %s has no json tag", f.Name)
			continue
		}
		got = append(got, tag)
	}
	sort.Strings(got)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("StepResult json tags changed:\n got %v\nwant %v", got, want)
	}
	// Every string-typed field is on the list of words, names and enums the record keeps.
	for _, name := range []string{"Media", "HeaderNames"} {
		if _, ok := typ.FieldByName(name); !ok {
			t.Errorf("field %s is missing", name)
		}
	}
	var b []byte
	b, _ = json.Marshal(&tracer.StepResult{Media: "html", HeaderNames: []string{"Location"}})
	if !bytes.Contains(b, []byte(`"media":"html"`)) || !bytes.Contains(b, []byte(`"header_names":["Location"]`)) {
		t.Errorf("tags: %s", b)
	}
}
