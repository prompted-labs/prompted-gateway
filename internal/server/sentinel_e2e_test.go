package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/prompted-labs/prompted-gateway/internal/gates"
	"github.com/prompted-labs/prompted-gateway/internal/observability"
	"github.com/prompted-labs/prompted-gateway/internal/observability/obstest"
	"github.com/prompted-labs/prompted-gateway/internal/stream"
	"github.com/prompted-labs/prompted-gateway/internal/upstream"
)

// This file is the end-to-end sentinel. The credential coverage matrix lives
// once, in internal/gates; this test iterates its
// two redactor columns and drives every planted form through the REAL handler
// chain: withCommon (request id, accumulator, response recorder), withAuth, the
// real routes and handlers, the server's own RedactingHandler wrapped around a
// text handler at DEBUG. Two kinds of carrier are used:
//
//   - the real routes, for the value layer: a client-chosen model name and a
//     request path both reach the `request` record (and the model name the
//     `warn_unknown_name` WARN) as logged values;
//   - a probe handler mounted behind the same withCommon and withAuth stack, which
//     logs a planted form through the server's own logger in the shapes a call
//     site uses (message, attribute, any, LogValuer, group, pre-bound), so the key
//     layer (fixed keys that no client can choose) is exercised too.
//
// Planted forms are assembled at run time in internal/gates, so this file
// carries no secret-shaped literal. Every value is synthetic; none is a credential.

const e2eRedacted = "<redacted>"

// e2eHolder is a LogValuer, the shape a credential-holding type uses to decide
// what it shows a logger; e2eGroupHolder resolves to a group.
type e2eHolder struct{ text string }

func (h e2eHolder) LogValue() slog.Value { return slog.StringValue(h.text) }

type e2eGroupHolder struct{ text string }

func (h e2eGroupHolder) LogValue() slog.Value {
	return slog.GroupValue(slog.String("inner", h.text))
}

// e2eForm is one planted form of one matrix row.
type e2eForm struct {
	row, name, key, text, value string
}

func (f e2eForm) id() string { return f.row + "/" + f.name }

// e2eForms returns the forms of every covered cell of the matrix column col.
func e2eForms(col gates.Column) []e2eForm {
	var out []e2eForm
	for _, r := range gates.CoverageMatrix {
		c := r.Cells[col]
		if !c.Covered {
			continue
		}
		for _, fn := range c.Forms {
			f, ok := r.Form(fn)
			if !ok {
				continue
			}
			out = append(out, e2eForm{row: r.ID, name: fn, key: f.Key, text: f.Text(), value: f.Value()})
		}
	}
	return out
}

// e2eLeaked reports what of value still shows in out: the whole value, or, for a
// JWT, its signature segment on its own (the segment the old redactor left behind).
func e2eLeaked(out, value string) []string {
	var found []string
	if strings.Contains(out, value) {
		found = append(found, "the whole value")
	}
	if strings.Count(value, ".") == 2 && strings.HasPrefix(value, gates.Join("ey", "J")) {
		if sig := gates.JWTSignature(value); strings.Contains(out, sig) {
			found = append(found, "the signature segment")
		}
	}
	return found
}

// e2eSelfShaped reports whether value is recognizable by its own shape (a JWT or an
// sk- key), so it is redacted without a context word such as a header name. An
// opaque bearer value is not: it is redacted only in the context that names it.
func e2eSelfShaped(value string) bool {
	return strings.HasPrefix(value, "sk-") ||
		(strings.Count(value, ".") == 2 && strings.HasPrefix(value, gates.Join("ey", "J")))
}

// e2eProbe returns the real handler chain with a probe in place of a route
// handler: withCommon, withAuth, then emit through the server's own logger with the
// request's own context.
func (l *lgServer) e2eProbe(emit func(ctx context.Context, lg *slog.Logger)) http.Handler {
	return l.srv.withCommon(l.srv.withAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		emit(r.Context(), l.srv.logger)
		w.WriteHeader(http.StatusOK)
	})))
}

// e2eServe serves one authenticated request through h and returns the response.
func e2eServe(h http.Handler, method, target, body string) *http.Response {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.Header.Set("x-api-key", testAPIKey)
	h.ServeHTTP(rec, req)
	return rec.Result()
}

// e2eChainChecks asserts the capture came through the real chain: at least one
// record, and every record carries exactly one request_id and it is the id the
// response header announced.
func e2eChainChecks(t *testing.T, where, out, rid string) {
	t.Helper()
	if rid == "" {
		t.Fatalf("%s: the response carries no request-id header, so the request did not pass the real chain", where)
	}
	recs := obstest.Parse(out)
	if len(recs) == 0 {
		t.Fatalf("%s: empty capture", where)
	}
	for _, r := range recs {
		if n := r.Count("request_id"); n != 1 {
			t.Errorf("%s: a record has %d request_id keys, want 1: %v", where, n, r.Pairs)
		} else if got := r.Val("request_id"); got != rid {
			t.Errorf("%s: record request_id %q, want the response header %q", where, got, rid)
		}
	}
}

// e2eNoLeak fails for every sentinel still present in out and requires the
// redaction marker, so a pass is not an accident of nothing being logged.
func e2eNoLeak(t *testing.T, where string, f e2eForm, out string) {
	t.Helper()
	if l := e2eLeaked(out, f.value); len(l) > 0 {
		t.Errorf("%s %s: %v survived in the log:\n%s", where, f.id(), l, out)
	}
	if !strings.Contains(out, e2eRedacted) {
		t.Errorf("%s %s: no redaction marker in the log:\n%s", where, f.id(), out)
	}
}

// TestEndToEndSentinel: every CoverageMatrix redactor cell's planted forms,
// through the real handler chain and the text handler, leave no sentinel in the
// capture, and the boundary case (a hyphenated word) is untouched.
func TestEndToEndSentinel(t *testing.T) {
	values := e2eForms(gates.ColRedactorValue)
	keys := e2eForms(gates.ColRedactorKey)

	// The matrix must really contribute: a gutted matrix must not pass by
	// iterating nothing. These rows carry the redactor value cells for JWTs and
	// sk- keys, and the key cells for the key fragments.
	seen := map[string]bool{}
	for _, f := range values {
		seen[f.row] = true
	}
	for _, id := range []string{"C-1", "C-2", "C-6"} {
		if !seen[id] {
			t.Fatalf("matrix contributes no redactor value form for %s", id)
		}
	}
	if len(values) < 8 || len(keys) < 15 {
		t.Fatalf("matrix contributes %d value forms and %d key forms; too few for the redactor cells", len(values), len(keys))
	}

	t.Run("value layer through the real routes", func(t *testing.T) {
		var warned int
		defer func() {
			// The unknown-name WARN is a log site of its own: some planted form must
			// have reached it, or this run proved nothing about it.
			if warned == 0 && !t.Failed() {
				t.Error("no planted form reached the unknown-name WARN")
			}
		}()
		for _, f := range values {
			t.Run(f.id(), func(t *testing.T) {
				// requested_model is bounded to 128 printable bytes before it is logged;
				// a longer planted form would be cut and the test would
				// pass for the wrong reason.
				if len(f.text) > 128 {
					t.Fatalf("planted form is %d bytes, over the model-name bound; shorten it in the matrix", len(f.text))
				}

				// Carrier 1: the model name of a real POST /v1/messages, sent as the planted
				// text (which may carry a space and so fail the name rule) and, for a value
				// whose shape alone gives it away, as the bare value. A valid but unknown name is refused 404 and logged
				// twice, on the request record and on the capped unknown-name WARN; a
				// name that fails the name rule is refused 400 and logged once, on the
				// request record, escaped and bounded.
				names := []string{f.text}
				if e2eSelfShaped(f.value) {
					names = append(names, f.value)
				}
				for _, name := range names {
					l := newLG(t, okUpstream(t, "x"))
					resp := e2eServe(l.srv.Handler(), http.MethodPost, "/v1/messages", lgModelBody(name))
					out := l.buf.String()
					switch resp.StatusCode {
					case http.StatusNotFound:
						if got := l.only(t, observability.EventWarnUnknownName).Val("requested_model"); !strings.Contains(got, e2eRedacted) {
							t.Errorf("model route: the WARN's requested_model was not redacted: %q", got)
						}
						warned++
					case http.StatusBadRequest:
						if n := len(obstest.Events(out, observability.EventWarnUnknownName)); n != 0 {
							t.Errorf("model route: an invalid name wrote %d unknown-name WARNs", n)
						}
					default:
						bb, _ := io.ReadAll(resp.Body)
						t.Fatalf("model route: status %d, want 404 or 400: %s", resp.StatusCode, bb)
					}
					e2eChainChecks(t, "model route", out, resp.Header.Get("request-id"))
					e2eNoLeak(t, "model route", f, out)
					if got := l.only(t, "request").Val("requested_model"); !strings.Contains(got, e2eRedacted) {
						t.Errorf("model route: the request record's requested_model was not redacted: %q", got)
					}
				}

				// Carrier 2: the path of a real GET on the batch routes, which the
				// request record logs as `path`.
				l := newLG(t, okUpstream(t, "x"))
				resp := e2eServe(l.srv.Handler(), http.MethodGet, "/v1/messages/batches/"+url.PathEscape(f.text), "")
				out := l.buf.String()
				e2eChainChecks(t, "path route", out, resp.Header.Get("request-id"))
				e2eNoLeak(t, "path route", f, out)
			})
		}
	})

	t.Run("value layer through the probe in the real chain", func(t *testing.T) {
		for _, f := range values {
			t.Run(f.id(), func(t *testing.T) {
				places := map[string]func(context.Context, *slog.Logger){
					"message": func(ctx context.Context, lg *slog.Logger) { lg.InfoContext(ctx, "seen: "+f.text) },
					"attribute": func(ctx context.Context, lg *slog.Logger) {
						lg.InfoContext(ctx, "event", slog.String("detail", f.text))
					},
					"any": func(ctx context.Context, lg *slog.Logger) { lg.InfoContext(ctx, "event", slog.Any("detail", f.text)) },
					"valuer": func(ctx context.Context, lg *slog.Logger) {
						lg.InfoContext(ctx, "event", slog.Any("detail", e2eHolder{f.text}))
					},
					"group": func(ctx context.Context, lg *slog.Logger) {
						lg.InfoContext(ctx, "event", slog.Group("req", slog.String("detail", f.text)))
					},
					"valuer group": func(ctx context.Context, lg *slog.Logger) {
						lg.InfoContext(ctx, "event", slog.Any("detail", e2eGroupHolder{f.text}))
					},
					"pre-bound": func(ctx context.Context, lg *slog.Logger) {
						lg.With(slog.String("detail", f.text)).InfoContext(ctx, "event")
					},
				}
				for place, emit := range places {
					l := newLG(t, okUpstream(t, "x"))
					resp := e2eServe(l.e2eProbe(emit), http.MethodGet, "/probe", "")
					if resp.StatusCode != http.StatusOK {
						t.Fatalf("%s: probe status %d", place, resp.StatusCode)
					}
					out := l.buf.String()
					e2eChainChecks(t, place, out, resp.Header.Get("request-id"))
					e2eNoLeak(t, place, f, out)
				}
			})
		}
	})

	t.Run("key layer through the probe in the real chain", func(t *testing.T) {
		for _, f := range keys {
			t.Run(f.id(), func(t *testing.T) {
				if f.key == "" {
					t.Fatalf("a key-layer form carries no key")
				}
				neutral := "zz-neutral-" + f.name + "-sentinel"
				l := newLG(t, okUpstream(t, "x"))
				resp := e2eServe(l.e2eProbe(func(ctx context.Context, lg *slog.Logger) {
					lg.InfoContext(ctx, "event", slog.String(f.key, neutral))
				}), http.MethodGet, "/probe", "")
				out := l.buf.String()
				e2eChainChecks(t, "key "+f.key, out, resp.Header.Get("request-id"))
				if strings.Contains(out, neutral) {
					t.Errorf("%s: a value under key %q survived:\n%s", f.id(), f.key, out)
				}
				if !strings.Contains(out, e2eRedacted) {
					t.Errorf("%s: no redaction marker for key %q:\n%s", f.id(), f.key, out)
				}
			})
		}
	})

	t.Run("boundary case is untouched", func(t *testing.T) {
		var seenNegative bool
		for _, r := range gates.CoverageMatrix {
			for _, n := range r.Negatives {
				if !hasColumn(n.Columns, gates.ColRedactorValue) {
					continue
				}
				seenNegative = true
				word, text := n.Form.Value(), n.Form.Text()

				// The text may fail the model-name rule (a space), which is a 400 with no
				// WARN; the bare word is a valid unknown name, which is a 404 with the
				// WARN. Both go to the request record untouched.
				l := newLG(t, okUpstream(t, "x"))
				resp := e2eServe(l.srv.Handler(), http.MethodPost, "/v1/messages", lgModelBody(text))
				e2eChainChecks(t, "negative model route", l.buf.String(), resp.Header.Get("request-id"))
				if got := l.only(t, "request").Val("requested_model"); got != text {
					t.Errorf("%s: the request record altered %q to %q", n.Form.Name, text, got)
				}
				l = newLG(t, okUpstream(t, "x"))
				resp = e2eServe(l.srv.Handler(), http.MethodPost, "/v1/messages", lgModelBody(word))
				if resp.StatusCode != http.StatusNotFound {
					t.Fatalf("%s: the bare word was refused %d, want 404", n.Form.Name, resp.StatusCode)
				}
				if got := l.only(t, "request").Val("requested_model"); got != word {
					t.Errorf("%s: the request record altered %q to %q", n.Form.Name, word, got)
				}
				if got := l.only(t, observability.EventWarnUnknownName).Val("requested_model"); got != word {
					t.Errorf("%s: the WARN altered %q to %q", n.Form.Name, word, got)
				}

				l = newLG(t, okUpstream(t, "x"))
				e2eServe(l.srv.Handler(), http.MethodGet, "/v1/messages/batches/"+url.PathEscape(word), "")
				if got := l.only(t, "request").Val("path"); !strings.HasSuffix(got, "/"+word) {
					t.Errorf("%s: the request record altered the path to %q", n.Form.Name, got)
				}

				l = newLG(t, okUpstream(t, "x"))
				e2eServe(l.e2eProbe(func(ctx context.Context, lg *slog.Logger) {
					lg.InfoContext(ctx, "event", slog.String("detail", text), slog.Any("holder", e2eHolder{text}))
				}), http.MethodGet, "/probe", "")
				if strings.Count(l.buf.String(), word) < 2 || strings.Contains(l.buf.String(), e2eRedacted) {
					t.Errorf("%s: the probe record altered the word:\n%s", n.Form.Name, l.buf.String())
				}
			}
		}
		if !seenNegative {
			t.Fatal("the matrix carries no redactor-value negative form")
		}
	})
}

func hasColumn(cols []gates.Column, c gates.Column) bool {
	for _, x := range cols {
		if x == c {
			return true
		}
	}
	return false
}

// e2eEveryValue returns the value of every planted form of every row, whichever
// column covers it, de-duplicated. At DEBUG none of them may appear anywhere in a
// capture of requests that carry them.
func e2eEveryValue() []string {
	seen := map[string]bool{}
	var out []string
	for _, r := range gates.CoverageMatrix {
		for _, f := range r.Forms {
			if v := f.Value(); !seen[v] {
				seen[v] = true
				out = append(out, v)
			}
		}
	}
	return out
}

// TestRequestMaterialNeverReachesTheDebugLog drives requests that carry the
// planted values in every place a client or an upstream controls (headers, query,
// body, system prompt, tool input, an upstream completion, an upstream error
// message, a mid-stream failure, a batch item) through the real routes at DEBUG,
// and asserts no planted value appears anywhere in the capture. The
// log never carries prompts, completions, tool arguments, upstream bodies or header
// values, so nothing here depends on the redactor catching it.
func TestRequestMaterialNeverReachesTheDebugLog(t *testing.T) {
	vals := e2eEveryValue()
	if len(vals) < 20 {
		t.Fatalf("matrix contributes %d planted values; too few", len(vals))
	}
	all := strings.Join(vals, " ")
	bearer := gates.Join("Bear", "er ")

	check := func(t *testing.T, l *lgServer, resps ...*http.Response) {
		t.Helper()
		out := l.buf.String()
		if out == "" {
			t.Fatal("empty capture")
		}
		for _, v := range vals {
			if lk := e2eLeaked(out, v); len(lk) > 0 {
				t.Errorf("planted value %q... leaked (%v):\n%s", v[:12], lk, out)
			}
		}
		for _, r := range resps {
			if r != nil && r.Header.Get("request-id") == "" {
				t.Errorf("a response carries no request-id: the request skipped the real chain")
			}
		}
	}
	leakyHeaders := func(req *http.Request) {
		req.Header.Set("Cookie", "session="+all)
		req.Header.Set("Proxy-Authorization", "Basic "+all)
		req.Header.Set("ChatGPT-Account-ID", vals[0])
		req.Header.Set("X-Probe-Carrier", all)
		req.Header.Set("Content-Type", "application/json")
	}
	do := func(l *lgServer, method, target, body string, hdr func(*http.Request)) *http.Response {
		req := httptest.NewRequest(method, target, strings.NewReader(body))
		hdr(req)
		rec := httptest.NewRecorder()
		l.h.ServeHTTP(rec, req)
		return rec.Result()
	}
	carrier := func(stream bool) string {
		s := ""
		if stream {
			s = `"stream":true,`
		}
		return `{"model":"claude-sonnet-4-5",` + s + `"max_tokens":64,` +
			`"system":` + lgQuote(all) + `,` +
			`"messages":[{"role":"user","content":` + lgQuote(all) + `},` +
			`{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"lookup","input":{"q":` + lgQuote(all) + `}}]},` +
			`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":` + lgQuote(all) + `}]}],` +
			`"tools":[{"name":"lookup","description":` + lgQuote(all) + `,"input_schema":{"type":"object","properties":{"q":{"type":"string"}}}}]}`
	}
	authed := func(req *http.Request) { leakyHeaders(req); req.Header.Set("x-api-key", testAPIKey) }

	t.Run("upstream completion in the body and headers", func(t *testing.T) {
		for _, stream := range []bool{false, true} {
			l := newLG(t, okUpstream(t, all))
			r := do(l, http.MethodPost, "/v1/messages?access_token="+url.QueryEscape(vals[0])+"&email="+url.QueryEscape(vals[len(vals)-1]), carrier(stream), authed)
			if r.StatusCode != http.StatusOK {
				t.Fatalf("stream=%v: status %d", stream, r.StatusCode)
			}
			check(t, l, r)
		}
	})

	t.Run("upstream error message", func(t *testing.T) {
		l := newLG(t, stubOf(func(context.Context, *upstream.Request) (stream.Source, error) {
			return nil, fmt.Errorf("transport: dial failed: %s", all)
		}))
		r := do(l, http.MethodPost, "/v1/messages", carrier(false), authed)
		if r.StatusCode < 500 {
			t.Fatalf("status %d, want a 5xx for a failed upstream", r.StatusCode)
		}
		check(t, l, r)
	})

	t.Run("mid-stream upstream failure", func(t *testing.T) {
		l := newLG(t, stubOf(sliceOpen(partialEvents(), fmt.Errorf("read: connection reset: %s", all))))
		r := do(l, http.MethodPost, "/v1/messages", carrier(true), authed)
		check(t, l, r)
	})

	t.Run("refused credentials", func(t *testing.T) {
		l := newLG(t, okUpstream(t, "x"))
		var rs []*http.Response
		for _, v := range []string{vals[0], gates.Join("s", "k-", "proj-") + "zz" + strings.Repeat("a1", 14)} {
			rs = append(rs, do(l, http.MethodPost, "/v1/messages", carrier(false), func(req *http.Request) {
				leakyHeaders(req)
				req.Header.Set("x-api-key", v)
				req.Header.Set("Authorization", bearer+v)
			}))
			rs = append(rs, do(l, http.MethodPost, "/v1/messages", carrier(false), func(req *http.Request) {
				leakyHeaders(req)
				req.Header.Set("Authorization", bearer+v)
			}))
		}
		for _, r := range rs {
			if r.StatusCode != http.StatusUnauthorized {
				t.Fatalf("status %d, want 401", r.StatusCode)
			}
		}
		check(t, l, rs...)
	})

	t.Run("batch item", func(t *testing.T) {
		l := newLG(t, okUpstream(t, all))
		inner := carrier(false)
		create := `{"requests":[{"custom_id":` + lgQuote(all) + `,"params":` + inner + `}]}`
		r := do(l, http.MethodPost, "/v1/messages/batches", create, authed)
		if r.StatusCode != http.StatusOK {
			t.Fatalf("batch create: status %d", r.StatusCode)
		}
		var b struct {
			ID string `json:"id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&b); err != nil || b.ID == "" {
			t.Fatalf("batch create: no id (%v)", err)
		}
		// The item runs in its own goroutine: wait on the batch state, never on time.
		waitBatchEnded(t, l.h, b.ID)
		check(t, l, r)
		if got := len(obstest.Events(l.buf.String(), "batch_item")); got != 1 {
			t.Errorf("got %d batch_item records, want 1:\n%s", got, l.buf.String())
		}
	})

	// An error that is not a typed one carries a Go text the upstream or a transport
	// controls. Neither the client nor the log may carry it: both get the fixed
	// internal text and the internal class.
	t.Run("untyped upstream error text reaches neither the client nor the log", func(t *testing.T) {
		const marker = "sentinel-error-text-4f2c9a"
		raw := errors.New("upstream said: " + marker)
		for _, tc := range []struct {
			name   string
			stream bool
			up     *stubUpstream
		}{
			{"open failure, non-streamed", false, stubOf(func(context.Context, *upstream.Request) (stream.Source, error) { return nil, raw })},
			{"open failure, streamed", true, stubOf(func(context.Context, *upstream.Request) (stream.Source, error) { return nil, raw })},
			{"mid-stream failure", true, stubOf(sliceOpen(partialEvents(), raw))},
			{"failing event in the stream", true, stubOf(sliceOpen(append(partialEvents(), stream.Event{Type: stream.EvError, Err: raw}), nil))},
		} {
			t.Run(tc.name, func(t *testing.T) {
				l := newLG(t, tc.up)
				r := do(l, http.MethodPost, "/v1/messages", carrier(tc.stream), authed)
				body, _ := io.ReadAll(r.Body)
				if strings.Contains(string(body), marker) {
					t.Errorf("the client response carries the error text: %s", body)
				}
				if !strings.Contains(string(body), "internal error") {
					t.Errorf("the client response lacks the fixed internal text: %s", body)
				}
				if out := l.buf.String(); strings.Contains(out, marker) {
					t.Errorf("the log carries the error text:\n%s", out)
				}
				if got := l.only(t, "request").Val("error_class"); got != "internal" {
					t.Errorf("error_class = %q, want internal", got)
				}
				if got := l.only(t, "upstream_call").Val("error_class"); got != "internal" {
					t.Errorf("upstream_call error_class = %q, want internal", got)
				}
			})
		}
	})

	// The canonical request has no header fields: whatever a client sends in a header
	// (credentials after the gate dropped them, cookies, proxy credentials, any
	// custom header) cannot be in what the upstream is handed.
	t.Run("header values never reach the upstream request", func(t *testing.T) {
		const marker = "sentinel-header-value-8d1e57"
		for _, streamed := range []bool{false, true} {
			up := newStub("ok")
			l := newLG(t, up)
			creds := []func(*http.Request){
				func(req *http.Request) { req.Header.Set("x-api-key", testAPIKey) },
				func(req *http.Request) { req.Header.Set("Authorization", bearer+testAPIKey) },
			}
			for _, setCred := range creds {
				r := do(l, http.MethodPost, "/v1/messages", carrier(streamed), func(req *http.Request) {
					req.Header.Set("Cookie", "session="+marker)
					req.Header.Set("Proxy-Authorization", "Basic "+marker)
					req.Header.Set("X-Probe-Carrier", marker)
					req.Header.Set("Content-Type", "application/json")
					setCred(req)
				})
				if r.StatusCode != http.StatusOK {
					t.Fatalf("streamed=%v: status %d, want 200", streamed, r.StatusCode)
				}
			}
			if n := up.Calls(); n != len(creds) {
				t.Fatalf("streamed=%v: the stub saw %d requests, want %d", streamed, n, len(creds))
			}
			up.mu.Lock()
			reqs := append([]*upstream.Request(nil), up.reqs...)
			up.mu.Unlock()
			for _, got := range reqs {
				b, err := json.Marshal(got)
				if err != nil {
					t.Fatalf("marshal request: %v", err)
				}
				for _, banned := range []string{marker, testAPIKey} {
					if strings.Contains(string(b), banned) {
						t.Errorf("streamed=%v: the upstream request carries a header-derived value %q: %s", streamed, banned, b)
					}
				}
			}
		}
	})
}
