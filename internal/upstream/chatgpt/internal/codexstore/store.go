package codexstore

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const (
	fileName      = "auth.json"
	maxStoreBytes = 1 << 20 // at most 1 MiB

	// Bounds on the two values that become header values. A real access token is
	// a few kilobytes; the account id is a short identifier.
	maxTokenBytes   = 32 << 10
	maxAccountBytes = 256

	// Transient reads: up to three more reads, 100 ms apart, about 300 ms in
	// all, before a short or unparsable read counts as a failure.
	transientRetries = 3
	transientGap     = 100 * time.Millisecond
)

// openFlags is the only flag set the store is ever opened with: read-only, and
// non-blocking so a FIFO at the path cannot hang the open (the descriptor check
// then refuses it). A test asserts no write flag is in it; the source gate keeps
// any other flag out of this package.
const openFlags = os.O_RDONLY | syscall.O_NONBLOCK

// openStore is the opener, a variable so tests can instrument it and confine it
// to a temporary tree.
var openStore = func(name string) (*os.File, error) { return os.OpenFile(name, openFlags, 0) }

// currentUID is the uid the store must belong to.
var currentUID = os.Getuid

// snapshot is one successful read: the token and the account id, swapped
// together as a pair, and the token's expiry.
type snapshot struct {
	token      Secret
	account    Secret
	hasAccount bool
	exp        time.Time
}

// rawStore is the decode target: exactly the three fields the gateway needs and a
// raw view of the fourth, used only for a presence check. refresh_token and
// id_token have no field, so the decoder never materialises them.
type rawStore struct {
	AuthMode string          `json:"auth_mode"`
	APIKey   json.RawMessage `json:"OPENAI_API_KEY"`
	Tokens   struct {
		AccessToken string `json:"access_token"`
		AccountID   string `json:"account_id"`
	} `json:"tokens"`
}

// readOnce opens the store read-only, checks the opened descriptor, reads it
// and decodes it. The second result is true when the failure is the transient
// kind (an empty, short or unparsable read).
func readOnce(path string) (*snapshot, bool, error) {
	f, err := openStore(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, false, newStoreError(ReasonMissing)
		}
		return nil, false, newStoreError(ReasonUnreadable)
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil {
		return nil, false, newStoreError(ReasonUnreadable)
	}
	if !fi.Mode().IsRegular() {
		return nil, false, newStoreError(ReasonNotRegular)
	}
	if uid, ok := fileOwner(fi); !ok || uid != currentUID() {
		return nil, false, newStoreError(ReasonWrongOwner)
	}
	if perm := fi.Mode().Perm(); perm&0o077 != 0 {
		e := newStoreError(ReasonLooseMode)
		e.mode = perm
		return nil, false, e
	}
	if fi.Size() > maxStoreBytes {
		return nil, false, newStoreError(ReasonTooLarge)
	}
	b, err := io.ReadAll(io.LimitReader(f, maxStoreBytes+1))
	if err != nil {
		return nil, false, newStoreError(ReasonUnreadable)
	}
	if len(b) > maxStoreBytes {
		return nil, false, newStoreError(ReasonTooLarge)
	}
	return decode(b)
}

// decode applies the store refusals, in order, to the bytes of one read.
func decode(b []byte) (*snapshot, bool, error) {
	var raw rawStore
	if err := json.Unmarshal(b, &raw); err != nil {
		var syn *json.SyntaxError
		transient := errors.As(err, &syn) || errors.Is(err, io.ErrUnexpectedEOF)
		return nil, transient, newStoreError(ReasonMalformed)
	}
	if raw.AuthMode != "chatgpt" {
		return nil, false, newStoreError(ReasonNotChatGPTMode)
	}
	if k := string(raw.APIKey); k != "" && k != "null" && k != `""` {
		return nil, false, newStoreError(ReasonAPIKeyPresent)
	}
	tok, acct := raw.Tokens.AccessToken, raw.Tokens.AccountID
	if tok == "" {
		return nil, false, newStoreError(ReasonNoToken)
	}
	if !headerSafe(tok, maxTokenBytes) || !headerSafe(acct, maxAccountBytes) {
		return nil, false, newStoreError(ReasonMalformed)
	}
	exp, ok := tokenExpiry(tok)
	if !ok {
		return nil, false, newStoreError(ReasonBadExpiry)
	}
	return &snapshot{token: newSecret(tok), account: newSecret(acct), hasAccount: acct != "", exp: exp}, false, nil
}

// headerSafe reports whether s can be a header value: visible ASCII only (so no
// space, control byte or non-ASCII byte), at most max bytes. Empty is safe (an
// absent account id).
func headerSafe(s string, max int) bool {
	if len(s) > max {
		return false
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; c < 0x21 || c > 0x7e {
			return false
		}
	}
	return true
}

// tokenExpiry reads the exp claim from the token's payload segment: base64 decode
// and JSON decode only, no signature check, no JWT library.
func tokenExpiry(tok string) (time.Time, bool) {
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return time.Time{}, false
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return time.Time{}, false
	}
	var claims struct {
		Exp *float64 `json:"exp"`
	}
	if json.Unmarshal(payload, &claims) != nil || claims.Exp == nil {
		return time.Time{}, false
	}
	e := *claims.Exp
	if math.IsNaN(e) || math.IsInf(e, 0) || e <= 0 || e > 1<<40 {
		return time.Time{}, false
	}
	return time.Unix(int64(e), 0), true
}

// load reads the store, retrying the transient failure kind.
func load(ctx context.Context, path string, clock Clock) (*snapshot, error) {
	for attempt := 0; ; attempt++ {
		snap, transient, err := readOnce(path)
		if err == nil {
			return snap, nil
		}
		if !transient || attempt >= transientRetries {
			return nil, err
		}
		if serr := clock.Sleep(ctx, transientGap); serr != nil {
			return nil, serr
		}
	}
}

// storePath joins the resolved directory and the file name.
func storePath(dir string) string { return filepath.Join(dir, fileName) }
