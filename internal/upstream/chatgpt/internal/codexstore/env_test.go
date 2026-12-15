package codexstore

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Table of values the pure rule set must accept or refuse.
func TestValidateCodexHome(t *testing.T) {
	abs := string(filepath.Separator) + "ok" + string(filepath.Separator) + "path"
	cases := []struct {
		name string
		in   string
		want error
	}{
		{"empty is valid", "", nil},
		{"absolute", abs, nil},
		{"trailing separator", abs + string(filepath.Separator), nil},
		{"relative", "rel/path", ErrEnvNotAbsolute},
		{"dot relative", "./x", ErrEnvNotAbsolute},
		{"tilde", "~/.codex", ErrEnvNotAbsolute},
		{"dot-dot in the middle", "/a/../b", ErrEnvDotDot},
		{"dot-dot at the end", "/a/..", ErrEnvDotDot},
		{"dots that are not an element", "/a/..b/c..", nil},
		{"NUL", "/a\x00b", ErrEnvCharacters},
		{"newline", "/a\nb", ErrEnvCharacters},
		{"tab inside", "/a\tb", ErrEnvCharacters},
		{"DEL", "/a\x7fb", ErrEnvCharacters},
		{"trailing newline", "/a/b\n", ErrEnvCharacters},
		{"trailing space", "/a/b ", ErrEnvWhitespace},
		{"leading space", " /a/b", ErrEnvWhitespace},
		{"trailing no-break space", "/a/b ", ErrEnvWhitespace},
		{"4096 bytes", "/" + strings.Repeat("a", 4095), nil},
		{"4097 bytes", "/" + strings.Repeat("a", 4096), ErrEnvCharacters},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := validateCodexHome(c.in)
			if !errors.Is(got, c.want) && !(got == nil && c.want == nil) {
				t.Fatalf("got %v, want %v", got, c.want)
			}
			if c.want != nil && got != c.want {
				t.Fatalf("got %v, want %v", got, c.want)
			}
		})
	}
}

func TestValidateCodexHomeOrder(t *testing.T) {
	// rule 2 before rule 3: a trailing newline is a character problem, not whitespace
	if err := validateCodexHome("/a\n"); err != ErrEnvCharacters {
		t.Errorf("got %v", err)
	}
	// rule 3 before rule 4: padded relative path reports whitespace
	if err := validateCodexHome(" rel"); err != ErrEnvWhitespace {
		t.Errorf("got %v", err)
	}
	// rule 4 before rule 5
	if err := validateCodexHome("../x"); err != ErrEnvNotAbsolute {
		t.Errorf("got %v", err)
	}
}

func TestEnvErrorsNeverCarryTheValue(t *testing.T) {
	for _, v := range []string{
		"rel/sentinel-path-value", "~/sentinel-path-value", "/sentinel-path-value/../x",
		"/sentinel-path-value ", "/sentinel-path-value\x00", " /sentinel-path-value",
		"/" + strings.Repeat("sentinel-path-value", 300),
	} {
		err := validateCodexHome(v)
		if err == nil {
			t.Fatalf("%q must be invalid", v)
		}
		if strings.Contains(err.Error(), "sentinel") || !strings.Contains(err.Error(), envName) {
			t.Errorf("error %q must name the variable and not the value", err.Error())
		}
	}
	// the process-level entry point too
	t.Setenv(envName, "rel/sentinel-path-value")
	if err := ValidateEnv(); !errors.Is(err, ErrEnvNotAbsolute) || strings.Contains(err.Error(), "sentinel") {
		t.Errorf("ValidateEnv = %v", err)
	}
	if _, err := storeDir(); !errors.Is(err, ErrEnvNotAbsolute) {
		t.Errorf("storeDir = %v", err)
	}
}

// ValidateEnv's error is the fixed sentinel text, byte for byte, for every
// rule, through the process-level entry point. Equality (not a substring check)
// also catches a wrapped error that appends the value in a form the sentinel
// word does not reveal.
func TestValidateEnvErrorIsTheFixedTextForEveryRule(t *testing.T) {
	const marker = "zz-marker-value"
	cases := []struct {
		name string
		val  string
		want error
	}{
		{"too long", "/" + strings.Repeat(marker, 300), ErrEnvCharacters},
		{"control byte", "/" + marker + "\x01", ErrEnvCharacters},
		{"del byte", "/" + marker + "\x7f", ErrEnvCharacters},
		{"leading space", " /" + marker, ErrEnvWhitespace},
		{"trailing space", "/" + marker + " ", ErrEnvWhitespace},
		{"relative", "rel/" + marker, ErrEnvNotAbsolute},
		{"tilde", "~/" + marker, ErrEnvNotAbsolute},
		{"dot dot", "/" + marker + "/../x", ErrEnvDotDot},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv(envName, c.val)
			err := ValidateEnv()
			if err == nil {
				t.Fatal("must be invalid")
			}
			if err.Error() != c.want.Error() || !errors.Is(err, c.want) {
				t.Errorf("error is not the fixed %q text", c.want.Error())
			}
			if strings.Contains(err.Error(), marker) || strings.Contains(err.Error(), c.val) {
				t.Error("error carries the value")
			}
		})
	}
	// Negative control: the same equality check must flag an error that echoes
	// the value, or the table above proves nothing.
	t.Run("control: an echoing error is detected", func(t *testing.T) {
		echo := fmt.Errorf("%w: %s", ErrEnvNotAbsolute, "rel/"+marker)
		if echo.Error() != ErrEnvNotAbsolute.Error() && strings.Contains(echo.Error(), marker) {
			return // detected, as the real table would detect it
		}
		t.Error("the detector misses an echoing error")
	})
	// Positive control: a valid value is accepted and yields no error text.
	t.Run("control: valid values pass", func(t *testing.T) {
		for _, v := range []string{"", "/" + marker, "/" + marker + "/"} {
			t.Setenv(envName, v)
			if err := ValidateEnv(); err != nil {
				t.Errorf("%q: %v", v, err)
			}
		}
	})
}

func TestValidateEnvReadsTheProcessEnvironment(t *testing.T) {
	opens := countOpens(t)
	t.Setenv(envName, "/valid/absolute/path")
	if err := ValidateEnv(); err != nil {
		t.Fatal(err)
	}
	t.Setenv(envName, "relative")
	if err := ValidateEnv(); err == nil {
		t.Fatal("a relative value must fail")
	}
	t.Setenv(envName, "")
	if err := ValidateEnv(); err != nil {
		t.Fatal("empty is valid")
	}
	// Validating the environment opens nothing.
	if opens.Load() != 0 {
		t.Errorf("ValidateEnv opened the store %d times", opens.Load())
	}
}

func TestStoreDirUsesTheSameRule(t *testing.T) {
	want := filepath.Join(string(filepath.Separator), "some", "dir")
	t.Setenv(envName, want+string(filepath.Separator))
	dir, err := storeDir()
	if err != nil || dir != want {
		t.Fatalf("dir=%q err=%v", dir, err)
	}
	if storePath(dir) != filepath.Join(want, "auth.json") {
		t.Error("the store file name changed")
	}
	// HOME unset: no location, a refusal and not a guess
	t.Setenv(envName, "")
	if err := os.Unsetenv(envName); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", "")
	if _, err := storeDir(); err == nil {
		t.Error("no CODEX_HOME and no HOME must be a refusal")
	}
}
