package observability

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/prompted-labs/prompted-gateway/internal/gates"
)

// This file runs the redactor columns of the credential coverage matrix
// (internal/gates/coverage.go) through the real handler chain: the
// RedactingHandler wrapped around the same text handler cmd/gateway uses. The
// matrix lives once, in gates; this test iterates it. The
// planted forms are assembled at run time there, so this file carries no
// secret-shaped literal.

func newTextLogger() (*slog.Logger, *bytes.Buffer) {
	buf := &bytes.Buffer{}
	return slog.New(NewRedactingHandler(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))), buf
}

// holder is a LogValuer, the shape a credential-holding type uses to decide
// what it shows a logger. Whatever it returns must pass through the redactor.
type holder struct{ text string }

func (h holder) LogValue() slog.Value { return slog.StringValue(h.text) }

// groupHolder returns a group, so the resolved value is not a scalar.
type groupHolder struct{ text string }

func (h groupHolder) LogValue() slog.Value {
	return slog.GroupValue(slog.String("inner", h.text))
}

// leaked reports whether out still carries value, or (for a JWT) its signature
// segment on its own.
func leaked(out, value string) []string {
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

// TestRedactorCoverageMatrixCells covers the two redactor columns. Value layer: every
// planted form, in the message, as an attribute under a neutral key, and behind
// a LogValuer, leaves no trace of its secret. Key layer: a neutral value under
// each planted key is replaced. Negatives are untouched.
func TestRedactorCoverageMatrixCells(t *testing.T) {
	t.Run("value layer", func(t *testing.T) {
		for _, r := range gates.CoverageMatrix {
			c := r.Cells[gates.ColRedactorValue]
			if !c.Covered {
				continue
			}
			for _, fn := range c.Forms {
				form, _ := r.Form(fn)
				text, value := form.Text(), form.Value()
				for place, emit := range map[string]func(*slog.Logger){
					"message":   func(l *slog.Logger) { l.Info("seen: " + text) },
					"attribute": func(l *slog.Logger) { l.Info("event", slog.String("detail", text)) },
					"any":       func(l *slog.Logger) { l.Info("event", slog.Any("detail", text)) },
					"valuer":    func(l *slog.Logger) { l.Info("event", slog.Any("detail", holder{text})) },
					"group": func(l *slog.Logger) {
						l.Info("event", slog.Group("req", slog.String("detail", text)))
					},
					"valuer group": func(l *slog.Logger) { l.Info("event", slog.Any("detail", groupHolder{text})) },
					"pre-bound":    func(l *slog.Logger) { l.With(slog.String("detail", text)).Info("event") },
				} {
					logger, buf := newTextLogger()
					emit(logger)
					out := buf.String()
					if f := leaked(out, value); len(f) > 0 {
						t.Errorf("%s/%s (%s): %v survived: %s", r.ID, fn, place, f, out)
					}
					if !strings.Contains(out, redactedValue) {
						t.Errorf("%s/%s (%s): no redaction marker in %s", r.ID, fn, place, out)
					}
				}
			}
		}
	})

	t.Run("key layer", func(t *testing.T) {
		for _, r := range gates.CoverageMatrix {
			c := r.Cells[gates.ColRedactorKey]
			if !c.Covered {
				continue
			}
			for _, fn := range c.Forms {
				form, _ := r.Form(fn)
				neutral := "zz-neutral-" + fn + "-sentinel"
				logger, buf := newTextLogger()
				logger.Info("event", slog.String(form.Key, neutral))
				out := buf.String()
				if strings.Contains(out, neutral) {
					t.Errorf("%s/%s: value under key %q was not redacted: %s", r.ID, fn, form.Key, out)
				}
				if !strings.Contains(out, redactedValue) {
					t.Errorf("%s/%s: no redaction marker for key %q: %s", r.ID, fn, form.Key, out)
				}
			}
		}
	})

	t.Run("negatives are untouched", func(t *testing.T) {
		for _, r := range gates.CoverageMatrix {
			for _, n := range r.Negatives {
				for _, col := range n.Columns {
					if col != gates.ColRedactorValue {
						continue
					}
					logger, buf := newTextLogger()
					logger.Info("event", slog.String("detail", n.Form.Text()))
					if !strings.Contains(buf.String(), n.Form.Value()) {
						t.Errorf("%s: negative %s was altered: %s", r.ID, n.Form.Name, buf.String())
					}
				}
			}
		}
	})

	t.Run("the matrix names only real patterns and fragments", func(t *testing.T) {
		have := map[string]bool{}
		for _, p := range valuePatterns {
			have[p.name] = true
		}
		for _, name := range gates.CitedPatterns(gates.CoverageMatrix, gates.ColRedactorValue) {
			if !have[name] {
				t.Errorf("the matrix cites redactor value pattern %s, which the redactor does not have", name)
			}
		}
		frag := map[string]bool{}
		for _, f := range sensitiveKeySubstrings {
			frag[f] = true
		}
		for _, name := range gates.CitedPatterns(gates.CoverageMatrix, gates.ColRedactorKey) {
			if !frag[name] {
				t.Errorf("the matrix cites key fragment %s, which the redactor does not have", name)
			}
		}
		// the content-scan key layer uses one fragment list; the redactor's is a superset
		for _, f := range gates.KeyFragments {
			if !frag[f] {
				t.Errorf("shared key fragment %s is missing from the redactor", f)
			}
		}
	})
}

// TestRedactorBoundaryAndSignature pins the two tightened shapes: the sk-
// pattern's left boundary re-emits the character it consumed, and a JWT's
// signature segment goes with the rest of the token.
func TestRedactorBoundaryAndSignature(t *testing.T) {
	key := gates.Join("s", "k-", "proj-") + strings.Repeat("a1", 14)
	for in, want := range map[string]string{
		"key=" + key + " end":                  "key=" + redactedValue + " end",
		key:                                    redactedValue,
		"(" + key + ")":                        "(" + redactedValue + ")",
		"risk-management-queue-handler-name-x": "risk-management-queue-handler-name-x",
		"task-" + strings.Repeat("abcde", 6):   "task-" + strings.Repeat("abcde", 6),
		gates.Join("s", "k-") + "short":        gates.Join("s", "k-") + "short",
		"a" + key:                              "a" + key, // no left boundary: part of a longer word
		"x-" + key:                             "x-" + key,
		"first " + key + " second " + key:      "first " + redactedValue + " second " + redactedValue,
		"Authorization: " + gates.Join("Bear", "er ") + "abc.def": "Authorization: " + redactedValue,
	} {
		if got := scrubString(in); got != want {
			t.Errorf("scrubString(%q) = %q, want %q", in, got, want)
		}
	}

	jwt := gates.Join("ey", "Jh", "bGciOiJIUzI1NiJ9") + "." + gates.Join("ey", "Jz", "dWIiOiJ4In0") + ".signature-segment-zz9"
	if got := scrubString("t=" + jwt + " done"); got != "t="+redactedValue+" done" {
		t.Errorf("a JWT must go whole, signature included, got %q", got)
	}
}

// TestRedactingHandler_BoundedUpstreamIDFields is the upstream-id field bound as a
// redaction rule: a value over the bound or outside the charset becomes the
// fixed sentinel with no raw byte of it in the log; a value of exactly the
// bound passes unchanged; the sentinel is idempotent.
func TestRedactingHandler_BoundedUpstreamIDFields(t *testing.T) {
	valid := func(n int) string { return strings.Repeat("a", n-1) + "9" }
	cases := []struct {
		field string
		value string
		want  string // the logged value
	}{
		{"upstream_response_id", valid(128), valid(128)},
		{"upstream_response_id", valid(129), invalidValue},
		{"upstream_response_id", "resp_01.AB:cd-ef", "resp_01.AB:cd-ef"},
		{"upstream_response_id", "has space", invalidValue},
		{"upstream_response_id", "line\nbreak", invalidValue},
		{"upstream_response_id", `quo"te`, invalidValue},
		{"upstream_response_id", "café", invalidValue},
		{"upstream_response_id", "\x1b[31mred", invalidValue},
		{"upstream_response_id", "", ""},
		{"upstream_response_id", invalidValue, invalidValue},
		{"upstream_reasoning_context", valid(64), valid(64)},
		{"upstream_reasoning_context", valid(65), invalidValue},
		{"upstream_reasoning_context", "high", "high"},
		{"upstream_reasoning_context", "bad value", invalidValue},
	}
	for _, c := range cases {
		logger, buf := newTextLogger()
		logger.Info("event", slog.String(c.field, c.value))
		out := buf.String()
		if c.want == invalidValue && c.value != invalidValue {
			if strings.Contains(out, c.value) || strings.ContainsAny(out, "\x1b") && c.value != "" {
				t.Errorf("%s=%q: a raw byte of the value reached the log: %q", c.field, c.value, out)
			}
		}
		if !strings.Contains(out, c.field+"="+quoteIfNeeded(c.want)) {
			t.Errorf("%s=%q: want logged value %q, got %q", c.field, c.value, c.want, out)
		}
	}

	t.Run("the sentinel is not a redaction placeholder", func(t *testing.T) {
		if strings.Contains(invalidValue, "redacted") {
			t.Error("the sentinel must not contain \"redacted\"")
		}
	})
	t.Run("other keys are not bounded", func(t *testing.T) {
		logger, buf := newTextLogger()
		logger.Info("event", slog.String("note", strings.Repeat("a b", 100)))
		if strings.Contains(buf.String(), invalidValue) {
			t.Error("an unlisted key was bounded")
		}
	})
	t.Run("through a LogValuer and a group", func(t *testing.T) {
		logger, buf := newTextLogger()
		logger.Info("event", slog.Group("up", slog.Any("upstream_response_id", holder{"bad value"})))
		if !strings.Contains(buf.String(), invalidValue) || strings.Contains(buf.String(), "bad value") {
			t.Errorf("not bounded through valuer and group: %s", buf.String())
		}
	})
}

// quoteIfNeeded renders v the way the slog text handler does: bare when it has
// no space, quote or control character, quoted otherwise. The empty string is
// quoted.
func quoteIfNeeded(v string) string {
	if v == "" {
		return `""`
	}
	if strings.ContainsAny(v, " \"=\n\t") {
		return `"` + v + `"`
	}
	return v
}

// TestRedactorKeepsNonStringScalars records that the redactor still leaves
// numbers and booleans alone under credential-named keys (the auth package's
// bearer_len and credential_presented fields).
func TestRedactorKeepsNonStringScalars(t *testing.T) {
	logger, buf := newTextLogger()
	logger.InfoContext(context.Background(), "event",
		slog.Int("input_tokens", 42), slog.Bool("credential_presented", true), slog.Int("bearer_len", 7))
	out := buf.String()
	for _, want := range []string{"input_tokens=42", "credential_presented=true", "bearer_len=7"} {
		if !strings.Contains(out, want) {
			t.Errorf("want %s in %s", want, out)
		}
	}
}
