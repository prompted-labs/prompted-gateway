package codexstore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/prompted-labs/prompted-gateway/internal/gates"
	"github.com/prompted-labs/prompted-gateway/internal/observability"
)

// held is a Secret built for one test, with every searchable piece of it.
type held struct {
	secret Secret
	raw    string
	pieces []string
}

func newHeld(tag string) held {
	raw := fakeToken(tag, inFuture(time.Hour))
	parts := strings.Split(raw, ".")
	return held{secret: newSecret(raw), raw: raw, pieces: append([]string{raw}, parts...)}
}

func (h held) assertAbsent(t *testing.T, what, out string) {
	t.Helper()
	for _, p := range h.pieces {
		if strings.Contains(out, p) {
			t.Errorf("%s carries a piece of the held value: %q", what, out)
			return
		}
	}
	// the secret-scan patterns (the secret-scan column of gates.CoverageMatrix) find nothing either
	for _, pat := range gates.SecretScanPatterns() {
		if hits := pat.Find(out, gates.ConsumerSecretScan); len(hits) > 0 {
			t.Errorf("%s trips %s: %v", what, pat.Name, hits)
		}
	}
}

type exportedHolder struct {
	Name  string
	Token Secret
}

type unexportedHolder struct {
	name  string
	token Secret
}

func TestSecretRendersRedactedUnderEveryVerb(t *testing.T) {
	h := newHeld("verbs")
	ptr := &h.secret
	subjects := map[string]any{
		"value":            h.secret,
		"pointer":          ptr,
		"slice":            []Secret{h.secret},
		"map":              map[string]Secret{"k": h.secret},
		"exported field":   exportedHolder{"n", h.secret},
		"unexported field": unexportedHolder{"n", h.secret},
		"pointer to both":  &unexportedHolder{"n", h.secret},
		"interface slice":  []any{h.secret, ptr},
		"snapshot":         &snapshot{token: h.secret, account: h.secret, hasAccount: true},
		"snapshot value":   snapshot{token: h.secret, account: h.secret},
	}
	for name, v := range subjects {
		for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%X", "%d", "%t", "%p", "%10.3v", "%-20s", "%T"} {
			out := fmt.Sprintf(verb, v)
			h.assertAbsent(t, name+" "+verb, out)
		}
		h.assertAbsent(t, name+" Sprint", fmt.Sprint(v))
		h.assertAbsent(t, name+" Sprintln", fmt.Sprintln(v))
	}
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x"} {
		if out := fmt.Sprintf(verb, h.secret); !strings.Contains(out, redactedText) && verb != "%q" && verb != "%x" {
			t.Errorf("%s of a Secret = %q, want the redacted text", verb, out)
		}
	}
	if h.secret.String() != redactedText || h.secret.GoString() != redactedText {
		t.Error("String/GoString")
	}
}

func TestSecretIsRedactedInErrorsAndWrapping(t *testing.T) {
	h := newHeld("errs")
	err := fmt.Errorf("outer: %v: %w", h.secret, errors.New("inner"))
	h.assertAbsent(t, "wrapped error", err.Error())
	err = fmt.Errorf("outer %s %+v %#v", h.secret, &h.secret, h.secret)
	h.assertAbsent(t, "formatted error", err.Error())
	// the package's own errors never take a value
	for _, e := range []error{errExpired, ErrHostNotPinned, newStoreError(ReasonMalformed), ErrEnvCharacters} {
		h.assertAbsent(t, "typed error", e.Error())
	}
}

func TestSecretMarshalsRedacted(t *testing.T) {
	h := newHeld("json")
	for name, v := range map[string]any{
		"value":      h.secret,
		"pointer":    &h.secret,
		"struct":     exportedHolder{"n", h.secret},
		"map":        map[string]any{"token": h.secret},
		"unexported": unexportedHolder{"n", h.secret},
		"snapshot":   &snapshot{token: h.secret},
	} {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		h.assertAbsent(t, "json "+name, string(b))
	}
	b, _ := h.secret.MarshalJSON()
	if string(b) != `"`+redactedText+`"` {
		t.Errorf("json = %s", b)
	}
	var decoded string
	if enc, _ := json.Marshal(h.secret); json.Unmarshal(enc, &decoded) != nil || decoded != redactedText {
		t.Errorf("encoding/json produced %s", enc)
	}
	if text, _ := h.secret.MarshalText(); string(text) != redactedText {
		t.Errorf("text = %s", text)
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetIndent("", " ")
	_ = enc.Encode(exportedHolder{"n", h.secret})
	h.assertAbsent(t, "indented json", buf.String())
}

func TestSecretNeverReachesALogRecord(t *testing.T) {
	h := newHeld("logs")
	acct := newHeld("logs-account")

	handlers := map[string]func(*bytes.Buffer) slog.Handler{
		"plain JSON handler": func(b *bytes.Buffer) slog.Handler {
			return slog.NewJSONHandler(b, &slog.HandlerOptions{Level: slog.LevelDebug})
		},
		"plain text handler": func(b *bytes.Buffer) slog.Handler {
			return slog.NewTextHandler(b, &slog.HandlerOptions{Level: slog.LevelDebug})
		},
		"redacting handler": func(b *bytes.Buffer) slog.Handler {
			return observability.NewRedactingHandler(slog.NewJSONHandler(b, &slog.HandlerOptions{Level: slog.LevelDebug}))
		},
	}
	for hname, mk := range handlers {
		t.Run(hname, func(t *testing.T) {
			var buf bytes.Buffer
			l := slog.New(mk(&buf))
			l.Debug("held", "k", h.secret, "p", &h.secret, "s", []Secret{h.secret}, "m", map[string]Secret{"a": h.secret})
			l.Info("held", slog.Any("any", h.secret), slog.Group("g", slog.Any("inner", h.secret)))
			l.With("bound", h.secret).Warn("held", "other", acct.secret)
			l.Error(fmt.Sprintf("%v %s", h.secret, acct.secret), "err", fmt.Errorf("wrapped %v", h.secret))
			h.assertAbsent(t, hname, buf.String())
			acct.assertAbsent(t, hname, buf.String())
			if !strings.Contains(buf.String(), redactedText) {
				t.Errorf("%s: expected the redacted marker in %s", hname, buf.String())
			}
		})
	}
}

// Defence in depth with the log redactor: if a caller ever logs the raw string
// despite the type, the redactor still removes it in every shape of the
// credential coverage matrix (gates.CoverageMatrix) that the held pair can take.
// (The Secret type exists so this layer is never the first.)
func TestRedactorBacksUpTheTypeForRawForms(t *testing.T) {
	h := newHeld("raw")
	acct := fakeAccount("raw")
	var buf bytes.Buffer
	l := slog.New(observability.NewRedactingHandler(slog.NewJSONHandler(&buf, nil)))
	l.Info("raw forms "+bearer(h.raw),
		"free_text", "calling with "+bearer(h.raw)+" now",
		"json_form", fmt.Sprintf(`{%q:%q}`, "access_"+"token", h.raw),
		"authorization", bearer(h.raw),
		"token", h.raw,
		accountName(), acct,
		"x-chatgpt-account-id", acct,
	)
	out := buf.String()
	h.assertAbsent(t, "redactor output", out)
	if strings.Contains(out, acct) {
		t.Errorf("the account id survived the key layer: %s", out)
	}
}

func TestZeroValueSecretIsSafe(t *testing.T) {
	var z Secret
	if z.IsSet() || z.String() != redactedText || z.value() != "" {
		t.Error("zero value")
	}
	if fmt.Sprintf("%v %+v %#v", z, z, z) == "" {
		t.Error("zero value formatting")
	}
	if !z.equal(Secret{}) || z.equal(newSecret("x")) {
		t.Error("equal on zero value")
	}
	if !newSecret("abc").IsSet() || newSecret("").IsSet() {
		t.Error("IsSet")
	}
}

func TestStoreNeverRendersItsContents(t *testing.T) {
	f := newFixture(t)
	tok, acct := fakeToken("store-fmt", inFuture(time.Hour)), fakeAccount("store-fmt")
	f.put(storeDoc(tok, acct), 0o600)
	s, _ := openFixture(t)
	held := held{pieces: append(strings.Split(tok, "."), tok, acct)}
	for _, verb := range []string{"%v", "%+v", "%#v", "%s"} {
		held.assertAbsent(t, "store "+verb, fmt.Sprintf(verb, s))
		held.assertAbsent(t, "store value "+verb, fmt.Sprintf(verb, *s.cur.Load()))
	}
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	held.assertAbsent(t, "store json", string(b))
}

// A panic whose value is a Secret prints through String. This runs a child copy
// of the test binary, because only a real panic exercises the runtime's printer.
func TestPanicMessageCarriesNoSecret(t *testing.T) {
	for _, mode := range []string{"value", "pointer", "struct", "error-wrapped"} {
		t.Run(mode, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestPanicHelper$", "-test.count=1")
			cmd.Env = append(os.Environ(), "CODEXSTORE_PANIC_HELPER="+mode)
			out, err := cmd.CombinedOutput()
			if err == nil {
				t.Fatalf("the helper did not panic: %s", out)
			}
			if !strings.Contains(string(out), "panic:") {
				t.Fatalf("no panic in the child output: %s", out)
			}
			newHeld("panic-"+mode).assertAbsent(t, "panic output", string(out))
		})
	}
}

func TestPanicHelper(t *testing.T) {
	mode := os.Getenv("CODEXSTORE_PANIC_HELPER")
	if mode == "" {
		t.Skip("child process only")
	}
	h := newHeld("panic-" + mode)
	switch mode {
	case "value":
		panic(h.secret)
	case "pointer":
		panic(&h.secret)
	case "struct":
		panic(unexportedHolder{"n", h.secret})
	default:
		panic(fmt.Errorf("wrapped: %v", h.secret))
	}
}

// An authorized request carries the pair in headers only; formatting the request
// by a careless caller is covered by the dump and format gates, and the stdlib
// would print headers, so this documents that the headers are the one sink.
func TestAuthorizedValueLivesOnlyInTheHeaders(t *testing.T) {
	f := newFixture(t)
	tok, acct := fakeToken("hdr", inFuture(time.Hour)), fakeAccount("hdr")
	f.put(storeDoc(tok, acct), 0o600)
	s, _ := openFixture(t)
	r := newReq(t)
	if err := s.stamp(r); err != nil {
		t.Fatal(err)
	}
	if r.URL.String() != target || r.Host != "chatgpt.com" || r.Method != "POST" {
		t.Error("the authorizer changed something besides headers")
	}
	for k := range r.Header {
		if k != http.CanonicalHeaderKey(authName()) && k != http.CanonicalHeaderKey(accountName()) {
			t.Errorf("unexpected header %q", k)
		}
	}
	_ = context.Background
}
