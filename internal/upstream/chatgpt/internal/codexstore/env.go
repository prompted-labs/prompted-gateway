package codexstore

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// envName is the one environment variable this package reads. No other
// non-test file names it (a source gate checks this).
const envName = "CODEX_HOME"

// maxEnvBytes is the longest accepted value.
const maxEnvBytes = 4096

// The four fixed refusal texts. Each names the variable and the rule, never the
// value.
var (
	ErrEnvNotAbsolute = errors.New("CODEX_HOME must be an absolute path; a leading ~ is not expanded")
	ErrEnvCharacters  = errors.New("CODEX_HOME contains characters that are not allowed")
	ErrEnvDotDot      = errors.New("CODEX_HOME must not contain a .. path element")
	ErrEnvWhitespace  = errors.New("CODEX_HOME has leading or trailing whitespace")
)

// ValidateEnv reads the process environment and applies the location rules to
// the store-location variable. The caller (the startup env parse) maps a non-nil
// result to exit 3 with reason env_invalid; it never reads or names the variable
// itself. The error text never carries the value.
func ValidateEnv() error {
	return validateCodexHome(envValue())
}

// envValue is the single read of the process environment.
func envValue() string {
	v, _ := os.LookupEnv(envName)
	return v
}

// validateCodexHome is the pure rule set, applied in this order:
//  1. empty is valid (the store then lives under the home directory);
//  2. longer than 4096 bytes, or a NUL, a byte below 0x20 or 0x7f: invalid;
//  3. leading or trailing whitespace: invalid;
//  4. not absolute: invalid (a leading ~ is not expanded);
//  5. any .. path element: invalid. A trailing separator is valid.
func validateCodexHome(v string) error {
	if v == "" {
		return nil
	}
	if len(v) > maxEnvBytes {
		return ErrEnvCharacters
	}
	for i := 0; i < len(v); i++ {
		if c := v[i]; c < 0x20 || c == 0x7f {
			return ErrEnvCharacters
		}
	}
	if strings.TrimSpace(v) != v {
		return ErrEnvWhitespace
	}
	if !filepath.IsAbs(v) {
		return ErrEnvNotAbsolute
	}
	for _, el := range strings.Split(filepath.ToSlash(v), "/") {
		if el == ".." {
			return ErrEnvDotDot
		}
	}
	return nil
}

// storeDir is the one resolution rule, used by Open: the validated variable if
// set, else the user's home directory plus ".codex".
func storeDir() (string, error) {
	v := envValue()
	if err := validateCodexHome(v); err != nil {
		return "", err
	}
	if v != "" {
		return filepath.Clean(v), nil
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "", newStoreError(ReasonMissing)
	}
	return filepath.Join(home, ".codex"), nil
}
