package models

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/prompted-labs/prompted-gateway/internal/upstream"
)

const validAliasJSON = `{"version":1,"native":["ollama"],"aliases":[` +
	`{"name":"claude-pgw-local","upstream":"ollama","model":"llama3.2:3b"},` +
	`{"name":"claude-pgw-chatgpt","upstream":"chatgpt","model":"gpt-example"}]}`

func mustParse(t *testing.T, content string) *Table {
	t.Helper()
	tbl, err := Parse([]byte(content), "test-aliases.json")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	return tbl
}

// ---------------------------------------------------------------------------
// Resolve is pure and total over the five outcomes.

type oracleSpec struct {
	aliases map[string][2]string // name -> {kind, model}
	native  map[string]bool
}

var (
	oracleValid  = regexp.MustCompile(`^[\x21-\x7e]{1,128}$`)
	oracleNative = regexp.MustCompile(`^(ollama|chatgpt)/(.+)$`)
)

// oracle is written from the resolution rules, independently of Resolve.
func oracle(name string, spec oracleSpec) (outcome int, kind, model string) {
	if !oracleValid.MatchString(name) {
		return 0, "", ""
	}
	if a, ok := spec.aliases[name]; ok {
		return 1, a[0], a[1]
	}
	if m := oracleNative.FindStringSubmatch(name); m != nil {
		if spec.native[m[1]] {
			return 2, m[1], m[2]
		}
		return 3, "", ""
	}
	return 4, "", ""
}

func TestResolvePureTotal(t *testing.T) {
	rng := rand.New(rand.NewSource(20261213))
	kinds := []upstream.Kind{upstream.KindOllama, upstream.KindChatGPT}
	models := []string{"llama3.2:3b", "qwen3:8b", "gpt-example", "library/x:1", "m"}
	aliasPool := []string{"claude-pgw-local", "claude-pgw-haiku", "claude-pgw-chatgpt", "pgw-a", "pgw-b", "x", "Local.Model_1"}
	seen := map[Outcome]int{}

	for tn := 0; tn < 60; tn++ {
		var native []upstream.Kind
		spec := oracleSpec{aliases: map[string][2]string{}, native: map[string]bool{}}
		for _, k := range kinds {
			if rng.Intn(2) == 0 {
				native = append(native, k)
				spec.native[k.String()] = true
			}
		}
		var rows []Alias
		for _, n := range aliasPool {
			if rng.Intn(2) == 0 {
				k := kinds[rng.Intn(2)]
				m := models[rng.Intn(len(models))]
				rows = append(rows, Alias{Name: n, Kind: k, Model: m})
				spec.aliases[n] = [2]string{k.String(), m}
			}
		}
		if len(rows) == 0 && len(native) == 0 {
			rows = append(rows, Alias{Name: "pgw-a", Kind: upstream.KindOllama, Model: "m"})
			spec.aliases["pgw-a"] = [2]string{"ollama", "m"}
		}
		tbl, err := NewTable("", native, rows)
		if err != nil {
			t.Fatalf("NewTable: %v", err)
		}
		snapshot := reflect.ValueOf(*tbl).Interface() // shallow copy of the struct
		aliasesBefore := append([]Alias(nil), tbl.Aliases...)

		for i := 0; i < 400; i++ {
			name := genName(rng, aliasPool, models)
			wantOut, wantKind, wantModel := oracle(name, spec)
			res, e1 := Resolve(name, tbl)
			res2, e2 := Resolve(name, tbl)
			if !reflect.DeepEqual(res, res2) || (e1 == nil) != (e2 == nil) {
				t.Fatalf("Resolve(%q) is not deterministic", name)
			}
			seen[res.Outcome]++
			if int(res.Outcome) != wantOut {
				t.Fatalf("Resolve(%q) outcome %d, oracle %d (table %+v native %v)", LogName(name), res.Outcome, wantOut, rows, native)
			}
			switch wantOut {
			case 1, 2:
				if e1 != nil {
					t.Fatalf("Resolve(%q) returned error %v on a route outcome", name, e1)
				}
				if res.Route.Kind.String() != wantKind || res.Route.Model != wantModel {
					t.Fatalf("Resolve(%q) route %v/%q, oracle %s/%q", name, res.Route.Kind, res.Route.Model, wantKind, wantModel)
				}
				wantVia := upstream.ViaAlias
				if wantOut == 2 {
					wantVia = upstream.ViaNative
				}
				if res.Route.Via != wantVia {
					t.Fatalf("Resolve(%q) via %v, want %v", name, res.Route.Via, wantVia)
				}
			default:
				if e1 == nil {
					t.Fatalf("Resolve(%q) outcome %d returned no error", LogName(name), wantOut)
				}
				if res.Route != (upstream.Route{}) {
					t.Fatalf("Resolve(%q) outcome %d returned a route %+v", LogName(name), wantOut, res.Route)
				}
			}
		}
		if !reflect.DeepEqual(snapshot, *tbl) || !reflect.DeepEqual(aliasesBefore, tbl.Aliases) {
			t.Fatalf("Resolve mutated the table")
		}
	}
	for _, o := range []Outcome{OutcomeInvalidName, OutcomeAlias, OutcomeNative, OutcomeNativeOff, OutcomeUnknown} {
		if seen[o] == 0 {
			t.Errorf("outcome %d (%s) never occurred in the property run", o, o)
		}
	}
	// A nil table is total too: validation, then native-off or unknown.
	if res, e := Resolve("ollama/m", nil); res.Outcome != OutcomeNativeOff || e == nil {
		t.Errorf("nil table native form: %+v %v", res, e)
	}
	if res, e := Resolve("m", nil); res.Outcome != OutcomeUnknown || e == nil {
		t.Errorf("nil table bare name: %+v %v", res, e)
	}
}

func genName(rng *rand.Rand, aliasPool, models []string) string {
	const printable = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_./:@"
	randStr := func(n int, alphabet string) string {
		b := make([]byte, n)
		for i := range b {
			b[i] = alphabet[rng.Intn(len(alphabet))]
		}
		return string(b)
	}
	kindParts := []string{"ollama", "chatgpt", "Ollama", "CHATGPT", "openai", "", "ollama2"}
	switch rng.Intn(9) {
	case 0:
		return aliasPool[rng.Intn(len(aliasPool))]
	case 1:
		return kindParts[rng.Intn(len(kindParts))] + "/" + models[rng.Intn(len(models))]
	case 2:
		return randStr(1+rng.Intn(20), printable)
	case 3: // invalid bytes: controls, space, high bytes
		return randStr(1+rng.Intn(10), printable) + string([]byte{byte(rng.Intn(0x21)), byte(0x7f + rng.Intn(0x81))}) + randStr(rng.Intn(4), printable)
	case 4: // mutated alias
		n := aliasPool[rng.Intn(len(aliasPool))]
		switch rng.Intn(4) {
		case 0:
			return strings.ToUpper(n)
		case 1:
			return n + randStr(1, printable)
		case 2:
			return n[:len(n)-1]
		}
		return "ollama/" + n
	case 5:
		return kindParts[rng.Intn(len(kindParts))] + "/"
	case 6:
		return ""
	case 7:
		return randStr(120+rng.Intn(20), "ab") // straddles the 128 limit
	}
	return "ollama/" + randStr(rng.Intn(8), printable)
}

func TestResolveMakesNoCalls(t *testing.T) {
	// The signature admits no function, context or client.
	rt := reflect.TypeOf(Resolve)
	if rt.NumIn() != 2 || rt.In(0).Kind() != reflect.String || rt.In(1) != reflect.TypeOf((*Table)(nil)) {
		t.Fatalf("Resolve signature = %v, want func(string, *Table)", rt)
	}

	opens := 0
	opener := func(path string) (File, error) {
		opens++
		return newFake(0o600, []byte(validAliasJSON), -1), nil
	}
	tbl, err := Load("aliases.json", WithOpener(opener))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if opens != 1 {
		t.Fatalf("Load opened %d times, want 1", opens)
	}

	rec := &recordingTransport{}
	old := http.DefaultTransport
	http.DefaultTransport = rec
	defer func() { http.DefaultTransport = old }()

	before := reflect.ValueOf(*tbl).Interface()
	for _, n := range []string{"claude-pgw-local", "ollama/x", "chatgpt/x", "nope", "a b", strings.Repeat("z", 400)} {
		Resolve(n, tbl)
	}
	if opens != 1 {
		t.Errorf("Resolve touched the file seam: %d opens", opens)
	}
	if rec.calls != 0 {
		t.Errorf("Resolve made %d HTTP calls", rec.calls)
	}
	if !reflect.DeepEqual(before, *tbl) {
		t.Errorf("Resolve changed the table")
	}
}

type recordingTransport struct{ calls int }

func (r *recordingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	r.calls++
	return nil, errors.New("network is not allowed in this test")
}

// ---------------------------------------------------------------------------
// Bad tables fail with file, rule, index or name, and fix.

func TestLoadRejectsBadTables(t *testing.T) {
	const path = "/cfg dir/prompted-gateway/aliases.json"
	oneAlias := func(name, up, model string) string {
		q := func(v string) string { b, _ := json.Marshal(v); return string(b) }
		return `{"version":1,"aliases":[{"name":` + q(name) + `,"upstream":` + q(up) + `,"model":` + q(model) + `}]}`
	}
	cases := []struct {
		name    string
		content string
		rule    []string // all must appear in the message
		absent  []string // none may appear
	}{
		{"duplicate names",
			`{"version":1,"aliases":[{"name":"a","upstream":"ollama","model":"m"},{"name":"a","upstream":"ollama","model":"m2"}]}`,
			[]string{"aliases[1].name", `"a"`, "duplicates aliases[0]"}, nil},
		{"unknown kind",
			`{"version":1,"aliases":[{"name":"a","upstream":"ollama","model":"m"},{"name":"b","upstream":"chatgpt2","model":"m"}]}`,
			[]string{`aliases[1].upstream is "chatgpt2"; allowed: ollama, chatgpt`}, nil},
		{"unknown top-level field", `{"version":1,"verison":2,"aliases":[{"name":"a","upstream":"ollama","model":"m"}]}`,
			[]string{`unknown field "verison"`, "the top level"}, nil},
		{"unknown alias field (base url)",
			`{"version":1,"aliases":[{"name":"a","upstream":"ollama","model":"m","base_url":"x"}]}`,
			[]string{`unknown field "base_url"`, "aliases[0]", "never URLs"}, nil},
		{"mis-cased field", `{"Version":1,"aliases":[{"name":"a","upstream":"ollama","model":"m"}]}`,
			[]string{`field "Version"`, `spelled "version"`}, nil},
		{"duplicate field", `{"version":1,"aliases":[{"name":"a","name":"b","upstream":"ollama","model":"m"}]}`,
			[]string{`field "name" appears twice`, "aliases[0]"}, nil},
		{"url model", oneAlias("a", "ollama", "https://user:hunter2@host.example/m"),
			[]string{"aliases[0].model", "URL", `"a"`}, []string{"hunter2", "https"}},
		{"url-looking model, other scheme", oneAlias("a", "ollama", "ftp://x"),
			[]string{"aliases[0].model", "URL"}, []string{"ftp"}},
		{"placeholder model", oneAlias("a", "ollama", "<ollama-model>"),
			[]string{"aliases[0].model", "placeholder", `"a"`}, []string{"<ollama-model>"}},
		{"placeholder alias name", oneAlias("<my-alias>", "ollama", "m"),
			[]string{"aliases[0].name", "placeholder"}, nil},
		{"closing placeholder char in model", oneAlias("a", "ollama", "m>"),
			[]string{"aliases[0].model", "placeholder"}, nil},
		{"missing version", `{"aliases":[{"name":"a","upstream":"ollama","model":"m"}]}`,
			[]string{`"version"`, "missing"}, nil},
		{"version 2", `{"version":2,"aliases":[{"name":"a","upstream":"ollama","model":"m"}]}`,
			[]string{`"version" is 2`, "only supported version is 1"}, nil},
		{"version string", `{"version":"1","aliases":[{"name":"a","upstream":"ollama","model":"m"}]}`,
			[]string{"version must be a whole number"}, nil},
		{"version zero", `{"version":0,"aliases":[]}`, []string{`"version" is 0`}, nil},
		{"no routes (empty aliases)", `{"version":1,"aliases":[]}`, []string{"no routes"}, nil},
		{"no routes (empty both)", `{"version":1,"native":[],"aliases":[]}`, []string{"no routes"}, nil},
		{"aliases not an array", `{"version":1,"aliases":{}}`, []string{"aliases must be an array"}, nil},
		{"native unknown kind", `{"version":1,"native":["ollama","gpt"]}`, []string{`native[1] is "gpt"; allowed: ollama, chatgpt`}, nil},
		{"native duplicate", `{"version":1,"native":["ollama","ollama"]}`, []string{"native[1] repeats native[0]"}, nil},
		{"native-form alias name", oneAlias("ollama/x", "ollama", "m"),
			[]string{"aliases[0].name", "native form", "reserved"}, nil},
		{"alias name with a space", oneAlias("a b", "ollama", "m"), []string{"aliases[0].name", "printable ASCII"}, nil},
		{"alias name with control char", oneAlias("a\x01b", "ollama", "m"),
			[]string{"aliases[0].name", `a\x01b`}, []string{"a\x01b"}},
		{"alias name too long", oneAlias(strings.Repeat("a", 129), "ollama", "m"),
			[]string{"aliases[0].name", "129 bytes", "limit is 128"}, []string{strings.Repeat("a", 129)}},
		{"empty alias name", oneAlias("", "ollama", "m"), []string{"aliases[0].name is empty"}, nil},
		{"empty model", oneAlias("a", "ollama", ""), []string{"aliases[0].model is empty"}, nil},
		{"model with control char", oneAlias("a", "ollama", "m\u0001x"), []string{"aliases[0].model", "control character"}, nil},
		{"empty upstream", oneAlias("a", "", "m"), []string{`aliases[0].upstream is ""`, "allowed: ollama, chatgpt"}, nil},
		{"trailing data", validAliasJSON + `{}`, []string{"extra data", "exactly one JSON object"}, nil},
		{"trailing garbage", validAliasJSON + "\nx", []string{"extra data"}, nil},
		{"top-level array", `[]`, []string{"top-level JSON value must be an object"}, nil},
		{"empty file", ``, []string{"the file is empty"}, nil},
		{"truncated json", `{"version":1,"aliases":[`, []string{"ends unexpectedly"}, nil},
		{"invalid utf-8", "{\"version\":1,\"native\":[\"ollama\"],\"x\":\"\xff\"}", []string{"not valid UTF-8"}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tbl, err := Parse([]byte(tc.content), path)
			if err == nil {
				t.Fatalf("Parse accepted %q: %+v", tc.content, tbl)
			}
			var le *LoadError
			if !errors.As(err, &le) {
				t.Fatalf("error is %T, want *LoadError", err)
			}
			msg := err.Error()
			if !strings.Contains(msg, path) {
				t.Errorf("message does not name the file path: %s", msg)
			}
			if !strings.Contains(msg, "Fix:") || le.Fix == "" || le.Rule == "" {
				t.Errorf("message lacks a rule or fix: %s", msg)
			}
			for _, want := range tc.rule {
				if !strings.Contains(msg, want) {
					t.Errorf("message lacks %q: %s", want, msg)
				}
			}
			for _, bad := range tc.absent {
				if strings.Contains(msg, bad) {
					t.Errorf("message echoes %q: %s", bad, msg)
				}
			}
			for i := 0; i < len(msg); i++ {
				if msg[i] < 0x20 || msg[i] >= 0x7f {
					t.Errorf("message has a raw control or non-ASCII byte %#x: %q", msg[i], msg)
					break
				}
			}
		})
	}

	t.Run("oversized content", func(t *testing.T) {
		big := []byte(`{"version":1,"native":["ollama"],"pad":"` + strings.Repeat("a", MaxFileBytes) + `"}`)
		_, err := Parse(big, path)
		if err == nil || !strings.Contains(err.Error(), "larger than") || !strings.Contains(err.Error(), path) {
			t.Fatalf("oversize error = %v", err)
		}
	})

	t.Run("json syntax error gives line and column", func(t *testing.T) {
		content := "{\n  \"version\": 1,\n  \"aliases\": [\n    { \"name\": \"a\", \"upstream\": \"ollama\", \"model\": \"m\", }\n  ]\n}\n"
		_, err := Parse([]byte(content), path)
		var le *LoadError
		if !errors.As(err, &le) {
			t.Fatalf("error = %v", err)
		}
		line := 4
		col := strings.Index(strings.Split(content, "\n")[3], "}") + 1
		if le.Line != line || le.Col != col {
			t.Errorf("position = line %d column %d, want line %d column %d (%v)", le.Line, le.Col, line, col, err)
		}
		if !strings.Contains(err.Error(), fmt.Sprintf("line %d, column %d", line, col)) || !strings.Contains(err.Error(), "syntax error") {
			t.Errorf("message = %s", err.Error())
		}
	})

	t.Run("structural error gives line and column", func(t *testing.T) {
		content := "{\n  \"version\": 1,\n  \"bogus\": true\n}\n"
		_, err := Parse([]byte(content), path)
		var le *LoadError
		if !errors.As(err, &le) || le.Line != 3 {
			t.Fatalf("error = %v (line %d)", err, le.Line)
		}
	})

	t.Run("the first error wins in file order", func(t *testing.T) {
		content := `{"version":1,"aliases":[{"name":"a","upstream":"ollama","model":"m"},{"name":"<b>","upstream":"zzz","model":""}]}`
		_, err := Parse([]byte(content), path)
		if err == nil || !strings.Contains(err.Error(), "aliases[1].name") {
			t.Fatalf("error = %v", err)
		}
	})

	t.Run("a valid table loads", func(t *testing.T) {
		tbl := mustParse(t, validAliasJSON)
		if len(tbl.Aliases) != 2 || tbl.Aliases[0].Name != "claude-pgw-local" || tbl.Aliases[1].Kind != upstream.KindChatGPT {
			t.Fatalf("aliases = %+v", tbl.Aliases)
		}
		if tbl.Path != "test-aliases.json" {
			t.Errorf("Path = %q", tbl.Path)
		}
	})
}

func TestTableEnablementAndLookup(t *testing.T) {
	tbl := mustParse(t, validAliasJSON)
	if got := tbl.EnabledKinds(); !reflect.DeepEqual(got, []upstream.Kind{upstream.KindOllama, upstream.KindChatGPT}) {
		t.Errorf("EnabledKinds = %v", got)
	}
	if !tbl.NativeEnabled(upstream.KindOllama) || tbl.NativeEnabled(upstream.KindChatGPT) {
		t.Errorf("NativeEnabled wrong")
	}
	if a, ok := tbl.Lookup("claude-pgw-chatgpt"); !ok || a.Kind != upstream.KindChatGPT || a.Model != "gpt-example" {
		t.Errorf("Lookup = %+v %v", a, ok)
	}
	if _, ok := tbl.Lookup("CLAUDE-PGW-LOCAL"); ok {
		t.Errorf("Lookup is case-insensitive")
	}
	// Derived enablement: native alone, alias alone.
	nat := mustParse(t, `{"version":1,"native":["chatgpt"]}`)
	if got := nat.EnabledKinds(); !reflect.DeepEqual(got, []upstream.Kind{upstream.KindChatGPT}) {
		t.Errorf("native-only EnabledKinds = %v", got)
	}
	al := mustParse(t, `{"version":1,"aliases":[{"name":"a","upstream":"chatgpt","model":"m"}]}`)
	if got := al.EnabledKinds(); !reflect.DeepEqual(got, []upstream.Kind{upstream.KindChatGPT}) {
		t.Errorf("alias-only EnabledKinds = %v", got)
	}
	if al.NativeEnabled(upstream.KindChatGPT) {
		t.Errorf("an alias must not enable native names")
	}
}

// ---------------------------------------------------------------------------
// Name validation: no echo, escaped bounded logging.

func TestNameValidation(t *testing.T) {
	tbl := mustParse(t, validAliasJSON)
	long := strings.Repeat("a", 10*1024)
	bad := []string{"a\x00b", "a\nb", "a\rb", "tab\there", "a b", "del\x7f", "caf" + string(rune(0xe9)), "", long, strings.Repeat("a", 129), "\x1b[31mred"}
	for _, name := range bad {
		res, e := Resolve(name, tbl)
		if res.Outcome != OutcomeInvalidName || e == nil {
			t.Errorf("Resolve(%q) = %+v, %v; want outcome 0 with an error", LogName(name), res, e)
			continue
		}
		if e.Status != http.StatusBadRequest || e.MessageID() != upstream.MsgModelNameInvalid || string(e.Type) != "invalid_request_error" {
			t.Errorf("Resolve(%q) error = status %d id %s type %s", LogName(name), e.Status, e.MessageID(), e.Type)
		}
		if name != "" && strings.Contains(e.Msg, name) {
			t.Errorf("error message echoes the name for %q", LogName(name))
		}
		if len(e.Msg) > 500 {
			t.Errorf("error message grew with the name: %d bytes", len(e.Msg))
		}
		got := LogName(name)
		if len(got) > MaxNameBytes {
			t.Errorf("LogName(%q) is %d bytes", got[:20], len(got))
		}
		for i := 0; i < len(got); i++ {
			if got[i] < 0x20 || got[i] > 0x7e {
				t.Errorf("LogName has a raw byte %#x: %q", got[i], got)
				break
			}
		}
	}
	if got := LogName("a\x00b"); got != `a\x00b` {
		t.Errorf("LogName(control) = %q", got)
	}
	if got := LogName("caf" + string(rune(0xe9))); got != "caf\\u00e9" {
		t.Errorf("LogName(non-ASCII) = %q", got)
	}
	if got := LogName("\xff"); got != `\xff` {
		t.Errorf("LogName(invalid utf-8) = %q", got)
	}
	if got := LogName(long); len(got) != MaxNameBytes || !strings.HasSuffix(got, "...") {
		t.Errorf("LogName(10 KB) = %d bytes, suffix %q", len(got), got[len(got)-4:])
	}
	if got := LogName(strings.Repeat("\x01", 500)); len(got) > MaxNameBytes || strings.HasSuffix(strings.TrimSuffix(got, "..."), `\`) {
		t.Errorf("LogName cut inside an escape: %q", got)
	}
	// Boundaries: 128 bytes is a valid name (unknown), not invalid.
	if res, _ := Resolve(strings.Repeat("a", 128), tbl); res.Outcome != OutcomeUnknown {
		t.Errorf("128-byte name outcome = %d", res.Outcome)
	}
	// A valid unknown name IS echoed (it passed step 0) and gets the 404.
	res, e := Resolve("some-model", tbl)
	if res.Outcome != OutcomeUnknown || e == nil || e.Status != http.StatusNotFound || !strings.Contains(e.Msg, "some-model") {
		t.Errorf("unknown name = %+v %v", res, e)
	}
}

func TestNativeOffMessageDistinct(t *testing.T) {
	tbl := mustParse(t, `{"version":1,"native":["ollama"],"aliases":[{"name":"a","upstream":"chatgpt","model":"m"}]}`)

	res, off := Resolve("chatgpt/gpt-example", tbl)
	if res.Outcome != OutcomeNativeOff || off == nil || off.MessageID() != upstream.MsgNativeOffChatGPT || off.Status != http.StatusNotFound {
		t.Fatalf("chatgpt native-off = %+v %v", res, off)
	}
	_, unknown := Resolve("gpt-example", tbl)
	if unknown == nil || unknown.MessageID() != upstream.MsgModelUnknown {
		t.Fatalf("unknown = %v", unknown)
	}
	if off.Msg == unknown.Msg || !strings.Contains(off.Msg, "native") || !strings.Contains(off.Msg, "chatgpt") {
		t.Errorf("native-off message %q is not distinct from unknown %q", off.Msg, unknown.Msg)
	}
	// An alias targeting chatgpt must not turn native chatgpt names on.
	if res, _ := Resolve("chatgpt/x", tbl); res.Outcome != OutcomeNativeOff {
		t.Errorf("alias enabled native: %+v", res)
	}
	// The ollama twin, and the on case.
	only := mustParse(t, `{"version":1,"native":["chatgpt"]}`)
	if res, e := Resolve("ollama/m", only); res.Outcome != OutcomeNativeOff || e == nil || e.MessageID() != upstream.MsgNativeOffOllama {
		t.Errorf("ollama native-off = %+v %v", res, e)
	}
	if res, e := Resolve("chatgpt/m", only); res.Outcome != OutcomeNative || e != nil || res.Route.Kind != upstream.KindChatGPT || res.Route.Model != "m" {
		t.Errorf("chatgpt native on = %+v %v", res, e)
	}
	// Models with slashes keep everything after the first slash.
	if res, _ := Resolve("ollama/library/x:1", tbl); res.Outcome != OutcomeNative || res.Route.Model != "library/x:1" {
		t.Errorf("slashed native model = %+v", res)
	}
	// A kind with an empty model, or an unknown/mis-cased kind, is unknown.
	for _, n := range []string{"ollama/", "Ollama/x", "openai/x", "/x"} {
		if res, _ := Resolve(n, tbl); res.Outcome != OutcomeUnknown {
			t.Errorf("Resolve(%q) outcome = %d, want unknown", n, res.Outcome)
		}
	}
}

// ---------------------------------------------------------------------------
// File mode is checked via the injected descriptor seam.

type fakeInfo struct {
	mode fs.FileMode
	size int64
	uid  int
}

func (f fakeInfo) Name() string       { return "aliases.json" }
func (f fakeInfo) Size() int64        { return f.size }
func (f fakeInfo) Mode() fs.FileMode  { return f.mode }
func (f fakeInfo) ModTime() time.Time { return time.Time{} }
func (f fakeInfo) IsDir() bool        { return f.mode.IsDir() }
func (f fakeInfo) Sys() any           { return struct{ Uid int }{f.uid} }

type fakeFile struct {
	info   fakeInfo
	r      io.Reader
	read   int
	closed bool
}

// newFake builds a descriptor with mode and content; size < 0 means len(content).
func newFake(mode fs.FileMode, content []byte, size int64) *fakeFile {
	if size < 0 {
		size = int64(len(content))
	}
	return &fakeFile{info: fakeInfo{mode: mode, size: size, uid: 4242}, r: bytes.NewReader(content)}
}

func (f *fakeFile) Stat() (fs.FileInfo, error) { return f.info, nil }
func (f *fakeFile) Read(p []byte) (int, error) {
	n, err := f.r.Read(p)
	f.read += n
	return n, err
}
func (f *fakeFile) Close() error { f.closed = true; return nil }

func TestFileModeStatSeam(t *testing.T) {
	const path = "/etc/pgw/aliases.json"
	opener := func(f *fakeFile) LoadOption {
		return WithOpener(func(p string) (File, error) {
			if p != path {
				t.Errorf("opener got path %q", p)
			}
			return f, nil
		})
	}

	// 0644 owned by another uid loads: there is no owner check.
	f := newFake(0o644, []byte(validAliasJSON), -1)
	if _, err := Load(path, opener(f)); err != nil {
		t.Errorf("0644 owned by another uid refused: %v", err)
	}
	if !f.closed {
		t.Errorf("descriptor not closed")
	}
	for _, mode := range []fs.FileMode{0o600, 0o640, 0o444, 0o755} {
		if _, err := Load(path, opener(newFake(mode, []byte(validAliasJSON), -1))); err != nil {
			t.Errorf("mode %04o refused: %v", mode, err)
		}
	}

	for _, mode := range []fs.FileMode{0o664, 0o646, 0o666, 0o620, 0o602, 0o777} {
		f := newFake(mode, []byte(validAliasJSON), -1)
		_, err := Load(path, opener(f))
		if err == nil {
			t.Errorf("mode %04o loaded", mode)
			continue
		}
		msg := err.Error()
		for _, want := range []string{path, "group- or world-writable", fmt.Sprintf("%04o", mode), "chmod 600", "Fix:"} {
			if !strings.Contains(msg, want) {
				t.Errorf("mode %04o message lacks %q: %s", mode, want, msg)
			}
		}
		if f.read != 0 {
			t.Errorf("mode %04o: content read before the mode check", mode)
		}
		if !f.closed {
			t.Errorf("mode %04o: descriptor not closed", mode)
		}
	}

	// Non-regular files.
	for _, mode := range []fs.FileMode{fs.ModeDir | 0o755, fs.ModeNamedPipe | 0o600, fs.ModeDevice | fs.ModeCharDevice | 0o600, fs.ModeSocket | 0o600} {
		_, err := Load(path, opener(newFake(mode, []byte(validAliasJSON), -1)))
		if err == nil || !strings.Contains(err.Error(), "not a regular file") || !strings.Contains(err.Error(), path) {
			t.Errorf("mode %v: error = %v", mode, err)
		}
	}

	// Oversize: by stat, and by a stat that under-reports the size.
	if _, err := Load(path, opener(newFake(0o600, []byte(validAliasJSON), MaxFileBytes+1))); err == nil ||
		!strings.Contains(err.Error(), "larger than") {
		t.Errorf("stat-oversize error = %v", err)
	}
	huge := bytes.Repeat([]byte{' '}, 4*MaxFileBytes)
	lying := newFake(0o600, huge, 10)
	if _, err := Load(path, opener(lying)); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Errorf("lying-size error = %v", err)
	}
	if lying.read > MaxFileBytes+1 {
		t.Errorf("read %d bytes of an oversized file; the limit is %d", lying.read, MaxFileBytes+1)
	}
	// Exactly the limit is allowed by size (content then fails on its own rules).
	exact := newFake(0o600, append([]byte(validAliasJSON), bytes.Repeat([]byte{' '}, MaxFileBytes-len(validAliasJSON))...), -1)
	if _, err := Load(path, opener(exact)); err != nil {
		t.Errorf("a file of exactly %d bytes refused: %v", MaxFileBytes, err)
	}

	// Open failures: a missing file is distinct from other errors.
	_, err := Load(path, WithOpener(func(string) (File, error) {
		return nil, &fs.PathError{Op: "open", Path: path, Err: fs.ErrPermission}
	}))
	var le *LoadError
	if !errors.As(err, &le) || le.Missing || !strings.Contains(err.Error(), "cannot be opened") {
		t.Errorf("permission error = %v", err)
	}
}

func TestLoadRealFiles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission bits")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "aliases.json")
	if err := os.WriteFile(path, []byte(validAliasJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	tbl, err := Load(path)
	if err != nil || tbl.Path != path {
		t.Fatalf("Load = %v, %v", tbl, err)
	}
	if err := os.Chmod(path, 0o664); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil || !strings.Contains(err.Error(), "group- or world-writable") {
		t.Errorf("0664 error = %v", err)
	}
	if _, err := Load(dir); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Errorf("directory error = %v", err)
	}
}

func TestMissingFileMessage(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "Application Support", "prompted-gateway")
	path := filepath.Join(dir, "aliases.json")
	_, err := Load(path)
	var le *LoadError
	if !errors.As(err, &le) || !le.Missing {
		t.Fatalf("error = %v", err)
	}
	msg := err.Error()
	for _, want := range []string{
		"does not exist",
		"mkdir -p '" + dir + "'",
		"aliases.example.json",
		"cp aliases.example.json '" + path + "'",
		"chmod 600 '" + path + "'",
		"GATEWAY_ALIAS_FILE",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("missing-file message lacks %q: %s", want, msg)
		}
	}
}

func TestDefaultAliasPath(t *testing.T) {
	got, err := DefaultAliasPath(func() (string, error) { return filepath.Join("cfg", "root"), nil })
	if err != nil || got != filepath.Join("cfg", "root", "prompted-gateway", "aliases.json") {
		t.Errorf("DefaultAliasPath = %q, %v", got, err)
	}
	for name, fn := range map[string]func() (string, error){
		"error": func() (string, error) { return "", errors.New("neither $XDG_CONFIG_HOME nor $HOME are defined") },
		"empty": func() (string, error) { return "", nil },
		"nil":   nil,
	} {
		p, err := DefaultAliasPath(fn)
		if err == nil || p != "" || !strings.Contains(err.Error(), "GATEWAY_ALIAS_FILE") {
			t.Errorf("%s: DefaultAliasPath = %q, %v", name, p, err)
		}
	}
	// The real function works in this environment or fails closed; it never
	// returns a relative path.
	if p, err := DefaultAliasPath(os.UserConfigDir); err == nil && !filepath.IsAbs(p) {
		t.Errorf("default path %q is not absolute", p)
	}
}

// ---------------------------------------------------------------------------
// The shipped example never loads unedited.

func TestExampleAliasFileFailsToLoad(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "aliases.example.json"))
	if err != nil {
		t.Fatalf("reading the example: %v", err)
	}
	if !json.Valid(data) {
		t.Fatalf("aliases.example.json is not valid JSON")
	}
	_, err = Parse(data, "aliases.example.json")
	var le *LoadError
	if !errors.As(err, &le) {
		t.Fatalf("the unedited example loaded or failed with %T: %v", err, err)
	}
	if !strings.Contains(err.Error(), "placeholder") || !strings.Contains(err.Error(), "aliases[0].model") {
		t.Errorf("example failure is not the placeholder rule: %v", err)
	}

	edited := strings.NewReplacer("<ollama-model>", "llama3.2:3b", "<chatgpt-model>", "gpt-example").Replace(string(data))
	tbl, err := Parse([]byte(edited), "aliases.json")
	if err != nil {
		t.Fatalf("the edited example does not load: %v", err)
	}
	var names []string
	for _, a := range tbl.Aliases {
		names = append(names, a.Name)
	}
	if !reflect.DeepEqual(names, []string{"claude-pgw-chatgpt", "claude-pgw-local", "claude-pgw-haiku"}) {
		t.Errorf("example alias names = %v", names)
	}
	if !tbl.NativeEnabled(upstream.KindOllama) || tbl.NativeEnabled(upstream.KindChatGPT) {
		t.Errorf("example native set is wrong")
	}
	if !reflect.DeepEqual(tbl.EnabledKinds(), []upstream.Kind{upstream.KindOllama, upstream.KindChatGPT}) {
		t.Errorf("example enabled kinds = %v", tbl.EnabledKinds())
	}
	for _, a := range tbl.Aliases {
		if strings.Contains(strings.ToLower(a.Name), "[1m]") {
			t.Errorf("alias %q carries a window suffix", a.Name)
		}
	}
}

// ---------------------------------------------------------------------------
// /v1/models for the alias table.

func TestAliasListDisclosure(t *testing.T) {
	tbl := mustParse(t, validAliasJSON)

	rec := &recordingTransport{}
	old := http.DefaultTransport
	http.DefaultTransport = rec
	defer func() { http.DefaultTransport = old }()

	var capCalls, egCalls int
	caps := func(k upstream.Kind, model string) upstream.CapabilitySet {
		capCalls++
		return upstream.CapabilitySet{Kind: k, Items: map[upstream.Item]upstream.Disposition{
			upstream.ItemCountTokens: {Status: upstream.StatusDegrade, Note: "estimated"},
			upstream.ItemCitations:   {Status: upstream.StatusTypedError, Note: "refused"},
			upstream.ItemPlanLimit:   {Status: upstream.StatusUnset},
		}}
	}
	egress := func(k upstream.Kind, model string) upstream.Egress {
		egCalls++
		if k == upstream.KindChatGPT {
			return upstream.EgressOpenAI
		}
		return upstream.EgressLocal
	}

	resp := NewAliasList(tbl, caps, egress)
	if capCalls != 2 || egCalls != 2 || rec.calls != 0 {
		t.Errorf("calls: caps %d egress %d http %d; want 2, 2, 0", capCalls, egCalls, rec.calls)
	}
	if len(resp.Data) != 2 || resp.HasMore || resp.FirstID == nil || *resp.FirstID != "claude-pgw-local" || *resp.LastID != "claude-pgw-chatgpt" {
		t.Fatalf("response = %+v", resp)
	}
	local := resp.Data[0]
	if local.ID != "claude-pgw-local" || local.Type != "model" ||
		local.DisplayName != "claude-pgw-local "+arrow+" ollama:llama3.2:3b" ||
		local.Upstream != "ollama" || local.UpstreamModel != "llama3.2:3b" || local.Egress != "local" {
		t.Errorf("local entry = %+v", local)
	}
	if resp.Data[1].Egress != "openai" || resp.Data[1].Upstream != "chatgpt" {
		t.Errorf("chatgpt entry = %+v", resp.Data[1])
	}
	if !strings.Contains(local.DisplayName, "\xe2\x86\x92") {
		t.Errorf("display_name lacks the U+2192 arrow bytes: %q", local.DisplayName)
	}
	capMap, ok := local.Capabilities.(map[string]AliasCapability)
	if !ok {
		t.Fatalf("capabilities type = %T", local.Capabilities)
	}
	if capMap["count_tokens"] != (AliasCapability{Status: "degrade", Note: "estimated"}) ||
		capMap["citations"].Status != "typed_error" {
		t.Errorf("capabilities = %+v", capMap)
	}
	if _, present := capMap["plan_limit"]; present {
		t.Errorf("an unset item was rendered")
	}

	body, err := json.Marshal(resp)
	if err != nil {
		t.Fatal(err)
	}
	s := string(body)
	for _, want := range []string{`"display_name":"claude-pgw-local ` + arrow + ` ollama:llama3.2:3b"`, `"upstream":"ollama"`, `"upstream_model":"gpt-example"`, `"egress":"openai"`, `"capabilities":{`, `"first_id":"claude-pgw-local"`, `"has_more":false`} {
		if !strings.Contains(s, want) {
			t.Errorf("JSON lacks %s: %s", want, s)
		}
	}
	// Native names are accepted by Resolve but not enumerated; nothing account-bearing.
	for _, bad := range []string{"ollama/", "chatgpt/", "account", "email", "plan\"", "access_token", "id_token", "refresh"} {
		if strings.Contains(s, bad) {
			t.Errorf("JSON contains %q: %s", bad, s)
		}
	}

	// Nil funcs: egress unknown, capabilities omitted, still no calls.
	bare, _ := json.Marshal(NewAliasList(tbl, nil, nil))
	if !strings.Contains(string(bare), `"egress":"unknown"`) || strings.Contains(string(bare), "capabilities") {
		t.Errorf("nil-func JSON = %s", bare)
	}
	// An egress func that returns "" also reads as unknown.
	blank := NewAliasList(tbl, nil, func(upstream.Kind, string) upstream.Egress { return "" })
	if blank.Data[0].Egress != "unknown" {
		t.Errorf("blank egress = %q", blank.Data[0].Egress)
	}
	// Empty and nil tables render an empty list with null cursors.
	empty, _ := json.Marshal(NewAliasList(nil, nil, nil))
	if string(empty) != `{"data":[],"first_id":null,"last_id":null,"has_more":false}` {
		t.Errorf("empty list = %s", empty)
	}
	if rec.calls != 0 {
		t.Errorf("%d HTTP calls", rec.calls)
	}
}
