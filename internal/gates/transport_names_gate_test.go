package gates

import (
	"regexp"
	"strings"
	"testing"
)

// Tests of the response-header-names gate. This file uses the directory constant
// tnDir (declared in transport_names_gate.go) and the shared helpers tportRun,
// tportExpect, tportMutate, tportAppend, tportRealSources, tportRequireScanned and
// credCopyOf.

const (
	tnStreamFile = tnDir + "stream.go"
	tnOtherFile  = tnDir + "transport.go"
	tnExtraFile  = tnDir + "extra.go"
)

// tnPinnedSrc is the pinned function as the real stream.go writes it, shaped for a
// planted tree.
const tnPinnedSrc = `package transport

import (
	"net/http"
	"sort"
)

func responseHeaderNames(h http.Header) []string {
	seen := make(map[string]bool, len(h))
	names := make([]string, 0, len(h))
	for k := range h {
		c := http.CanonicalHeaderKey(k)
		if !seen[c] {
			seen[c] = true
			names = append(names, c)
		}
	}
	sort.Strings(names)
	return names
}
`

// tnTree plants a transport directory: stream.go with the pinned function, the one
// call site, and extraDecls at file level plus body inside the calling function.
func tnTree(extraDecls, body string) map[string]string {
	return map[string]string{
		tnStreamFile: tnPinnedSrc,
		tnOtherFile: "package transport\n\nimport \"net/http\"\n\n" + extraDecls +
			"\nfunc open(resp *http.Response, req *http.Request, w http.ResponseWriter) {\n" +
			"\t_ = responseHeaderNames(resp.Header)\n" + body + "}\n",
	}
}

func TestTransportHeaderNamesGate(t *testing.T) {
	t.Run("the real tree has no violation", func(t *testing.T) {
		tportRequireScanned(t, tnDir)
		hits, err := RunTransportHeaderNamesGate(repoRoot(t))
		if err != nil {
			t.Fatal(err)
		}
		if v := CredentialViolations(hits); len(v) != 0 {
			t.Errorf("violations: %v", v)
		}
	})
	t.Run("the planted good tree passes", func(t *testing.T) {
		tportExpect(t, tnTree("", ""), RunTransportHeaderNamesGate, false, "")
	})
	t.Run("planted: the one call uses the request header", func(t *testing.T) {
		tree := tnTree("", "")
		tree[tnOtherFile] = strings.Replace(tree[tnOtherFile], "responseHeaderNames(resp.Header)", "responseHeaderNames(req.Header)", 1)
		tportExpect(t, tree, RunTransportHeaderNamesGate, true, "response header names")
	})
	t.Run("planted: the pinned function with two ranges, each over keys only", func(t *testing.T) {
		tree := tnTree("", "")
		tree[tnStreamFile] = strings.Replace(tree[tnStreamFile], "\tsort.Strings(names)", "\tfor kk := range h {\n\t\tnames = append(names, http.CanonicalHeaderKey(kk))\n\t}\n\tsort.Strings(names)", 1)
		tportExpect(t, tree, RunTransportHeaderNamesGate, true, "exactly one range")
	})
	t.Run("an empty tree is flagged, not passed", func(t *testing.T) {
		tportExpect(t, map[string]string{"internal/x/x.go": "package x\n"}, RunTransportHeaderNamesGate, true, "declared exactly once")
	})
	t.Run("test files and other directories are out of scope", func(t *testing.T) {
		tree := tnTree("", "")
		tree[tnDir+"x_test.go"] = "package transport\n\nfunc g(h http.Header) { for k, v := range h { _, _ = k, v } }\n"
		tree[tportChatGPTDir+"route/r.go"] = "package route\n\nfunc g(h http.Header) { for k, v := range h { _, _ = k, v } }\n"
		tportExpect(t, tree, RunTransportHeaderNamesGate, false, "")
	})

	// Controls: the reads and positions the rule allows.
	controls := map[string]string{
		"Get Retry-After":                     "\t_ = resp.Header.Get(\"Retry-After\")\n",
		"Values Retry-After":                  "\t_ = resp.Header.Values(\"Retry-After\")\n",
		"Get content-type":                    "\t_ = resp.Header.Get(\"content-type\")\n",
		"len of the header map":               "\t_ = len(resp.Header)\n",
		"request Set allowlist":               "\treq.Header.Set(\"Accept\", \"text/event-stream\")\n",
		"request Del":                         "\treq.Header.Del(\"Accept\")\n",
		"a string-keyed map of another shape": "\t_ = map[string]int{}\n",
	}
	for name, body := range controls {
		t.Run("control: "+name, func(t *testing.T) {
			tportExpect(t, tnTree("", body), RunTransportHeaderNamesGate, false, "")
		})
	}

	// Planted violations.
	turn := Join("X-Co", "dex-Turn-State")
	type plant struct{ decls, body string }
	plants := map[string]plant{
		"a helper taking http.Header, called with resp.Header": {"func dump(h http.Header) { for k, v := range h { println(k, v) } }\n", "\tdump(resp.Header)\n"},
		"an alias of the header map, ranged with values":       {"", "\thd := resp.Header\n\tfor k, v := range hd {\n\t\tprintln(k, v)\n\t}\n"},
		"maps.Copy of the header map":                          {"", "\tmaps.Copy(dst, resp.Header)\n"},
		"Write of the header map":                              {"", "\t_ = resp.Header.Write(w)\n"},
		"a struct holding http.Header built from resp.Header":  {"type box struct{ h http.Header }\n", "\t_ = box{h: resp.Header}\n"},
		"an indexed read of a value":                           {"", "\t_ = resp.Header[\"Set-Cookie\"][0]\n"},
		"maps.Keys over a header parameter":                    {"func ks(h http.Header) { for k := range maps.Keys(h) { println(k) } }\n", ""},
		"Get with a variable name":                             {"", "\tn := \"X-Y\"\n\t_ = resp.Header.Get(n)\n"},
		"the pinned function called with the request header":   {"", "\t_ = responseHeaderNames(req.Header)\n"},
		"a header map from ResponseWriter.Header()":            {"", "\th := w.Header()\n\tfor k, v := range h {\n\t\tprintln(k, v)\n\t}\n"},
		"a map[string][]string parameter":                      {"func f(m map[string][]string) {}\n", ""},
		"range over the trailer":                               {"", "\tfor k := range resp.Trailer {\n\t\tprintln(k)\n\t}\n"},
		"Get Set-Cookie":                                       {"", "\t_ = resp.Header.Get(\"Set-Cookie\")\n"},
		"Values set-cookie":                                    {"", "\t_ = resp.Header.Values(\"set-cookie\")\n"},
		"Get of the turn-state name":                           {"", "\t_ = resp.Header.Get(\"" + turn + "\")\n"},
		"Get of a plus chain":                                  {"", "\t_ = resp.Header.Get(\"Set-\" + \"Cookie\")\n"},
		"a type conversion to http.Header":                     {"", "\t_ = http.Header(nil)\n"},
		"a make of a header map":                               {"", "\t_ = make(http.Header)\n"},
		"a textproto.MIMEHeader field":                         {"type mh struct{ m textproto.MIMEHeader }\n", ""},
		"a url.Values result":                                  {"func uv() url.Values { return nil }\n", ""},
		"the header map passed to another call":                {"", "\tsink(resp.Header)\n"},
		"the header map returned":                              {"func hm(resp *http.Response) interface{} { return resp.Header }\n", ""},
		"the header map ranged directly":                       {"", "\tfor k := range resp.Header {\n\t\tprintln(k)\n\t}\n"},
		"the header map cloned":                                {"", "\t_ = resp.Header.Clone()\n"},
		"a second call of the pinned function":                 {"", "\t_ = responseHeaderNames(resp.Header)\n"},
		"the pinned function called with another base":         {"", "\t_ = responseHeaderNames(r.Header)\n"},
	}
	for name, p := range plants {
		t.Run("planted: "+name, func(t *testing.T) {
			tportExpect(t, tnTree(p.decls, p.body), RunTransportHeaderNamesGate, true, "response header names")
		})
	}
}

// The gate must bite on the real transport source: mutations of the pinned
// function and its call site, applied to a copy of the real files.
func TestTransportHeaderNamesGateOnRealSource(t *testing.T) {
	files := tportRealSources(t, tnDir)
	tportExpect(t, credCopyOf(files), RunTransportHeaderNamesGate, false, "")
	rx := func(s string) *regexp.Regexp { return regexp.MustCompile(s) }
	const rangeLine = `for k := range h {`
	insertAfterRange := func(text string) func() map[string]string {
		return func() map[string]string {
			return tportMutate(t, files, rx(regexp.QuoteMeta(rangeLine)), rangeLine+"\n\t\t"+text)
		}
	}
	mutations := []struct {
		name string
		mut  func() map[string]string
	}{
		{"a value variable", func() map[string]string {
			return tportMutate(t, files, rx(regexp.QuoteMeta(rangeLine)), "for k, v := range h {\n\t\t_ = v")
		}},
		{"h indexed by the key", insertAfterRange("_ = h[k]")},
		{"the raw key appended", insertAfterRange("names = append(names, k)")},
		{"a second range", func() map[string]string {
			return tportMutate(t, files, rx(`sort\.Strings\(names\)`), "for kk := range h {\n\t\t_ = kk\n\t}\n\tsort.Strings(names)")
		}},
		{"the parameter renamed", func() map[string]string {
			return tportMutate(t, files, rx(`func responseHeaderNames\(h http\.Header\)`), "func responseHeaderNames(hdr http.Header)")
		}},
		{"an extra parameter", func() map[string]string {
			return tportMutate(t, files, rx(`func responseHeaderNames\(h http\.Header\)`), "func responseHeaderNames(h http.Header, n int)")
		}},
		{"a changed result", func() map[string]string {
			return tportMutate(t, files, rx(`func responseHeaderNames\(h http\.Header\) \[\]string`), "func responseHeaderNames(h http.Header) string")
		}},
		{"a changed element type", func() map[string]string {
			return tportMutate(t, files, rx(`func responseHeaderNames\(h http\.Header\) \[\]string`), "func responseHeaderNames(h http.Header) []byte")
		}},
		{"h passed to another function", insertAfterRange("sink(h)")},
		{"the key passed to another function", insertAfterRange("sink(k)")},
		{"h assigned to a variable", insertAfterRange("hh := h\n\t\t_ = hh")},
		{"the function renamed (no declaration, no call)", func() map[string]string {
			return tportMutate(t, files, rx(`responseHeaderNames`), "responseNames")
		}},
		{"the function moved out of stream.go", func() map[string]string {
			fn := rx(`(?s)func responseHeaderNames\(h http\.Header\) \[\]string \{.*?\n\}\n`).FindString(files[tnStreamFile])
			if fn == "" {
				t.Fatal("the pinned function was not found in the real stream.go")
			}
			mut := tportMutate(t, files, rx(`(?s)func responseHeaderNames\(h http\.Header\) \[\]string \{.*?\n\}\n`), "")
			return tportAppend(mut, tnDir+"client.go", fn)
		}},
		{"a second call site", func() map[string]string {
			return tportAppend(files, tnOtherFile, "func tnRogue(resp *http.Response) { _ = responseHeaderNames(resp.Header) }\n")
		}},
		{"the request header passed to the function", func() map[string]string {
			return tportAppend(files, tnOtherFile, "func tnRogue(req *http.Request) []string { return responseHeaderNames(req.Header) }\n")
		}},
		{"the header map handed to a helper", func() map[string]string {
			return tportAppend(files, tnOtherFile, "func tnRogue(resp *http.Response) { tnSink(resp.Header) }\n")
		}},
	}
	for _, m := range mutations {
		t.Run(m.name, func(t *testing.T) {
			tportExpect(t, m.mut(), RunTransportHeaderNamesGate, true, "response header names")
		})
	}
}
