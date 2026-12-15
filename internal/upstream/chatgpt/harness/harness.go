package harness

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// ScanFunc is the content-scan column of the credential coverage matrix as the
// harness uses it: given a file name and its bytes, the names of the patterns
// that report it. It returns names only, never matched text. The caller supplies it
// (the engine lives in internal/gates, which shipped code may not import).
type ScanFunc func(name string, data []byte) []string

// Config configures New.
type Config struct {
	// Root is the repository root: the directory archives are written under.
	Root string
	// Thing is the evidence subdirectory name, default "live".
	Thing string
	// Clock replaces the wall clock (tests). Archive names use its UTC time.
	Clock func() time.Time
	// Scan is the content-scan function. Required: a harness without the scan
	// would archive on the redactor's word alone.
	Scan ScanFunc
	// Homes adds home-directory spellings to the ones learned from the process
	// (tests, or a transcript made on another machine).
	Homes []string
	// AccountNames adds account names to the ones learned from the home paths.
	AccountNames []string
}

// The kinds of leak a finding can name. They are fixed text: a finding never
// carries a value.
const (
	kindToken    = "access token"
	kindAccount  = "account id"
	kindEncrypt  = "encrypted_content value"
	kindOther    = "credential value"
	kindHome     = "home directory"
	kindUserName = "account name"
	kindScanned  = "content-scan "
)

// minEncryptedLen is the shortest encrypted_content value the harness registers
// for the verbatim scan. A shorter value is still redacted, but registering it
// would make the scan fire on ordinary text.
const minEncryptedLen = 16

// Harness is the evidence writer. It is safe for concurrent use.
type Harness struct {
	root  string
	thing string
	clock func() time.Time
	scan  ScanFunc
	homes []string // home spellings, longest first
	names []string // account names

	// redactFn replaces Redact in tests that must show the post-write scan
	// holds when the redactor misses something.
	redactFn func(h *Harness, data []byte) []byte

	mu      sync.Mutex
	secrets []secret
}

// secret is one verbatim value to look for, with the renderings it can take in
// a JSON or text file.
type secret struct {
	kind  string
	forms [][]byte
}

// ErrLeak is the sentinel behind *LeakError and *CheckError.
var ErrLeak = errors.New("harness: a record held a credential, home path or scan hit")

// LeakError reports a record the harness refused. It names kinds, never values.
type LeakError struct {
	// Path is the repository-relative path of the record.
	Path string
	// Kinds are the kinds of finding, sorted.
	Kinds []string
	// Removed says whether the harness removed the file it had just written.
	Removed bool
}

func (e *LeakError) Error() string {
	s := "harness: " + e.Path + " was refused: " + strings.Join(e.Kinds, ", ")
	if e.Removed {
		return s + " (the file was removed)"
	}
	return s
}

// Is makes errors.Is(err, ErrLeak) true.
func (e *LeakError) Is(target error) bool { return target == ErrLeak }

// New builds a harness. It learns the home-directory spellings and account
// names of this process; if it can learn no home directory it fails, rather
// than archive with the home-path rule silently off.
func New(cfg Config) (*Harness, error) {
	if cfg.Scan == nil {
		return nil, errors.New("harness: Config.Scan is required")
	}
	if cfg.Root == "" {
		return nil, errors.New("harness: Config.Root is required")
	}
	root, err := filepath.Abs(cfg.Root)
	if err != nil {
		return nil, err
	}
	if fi, err := os.Stat(root); err != nil || !fi.IsDir() {
		return nil, errors.New("harness: Config.Root is not a directory")
	}
	thing := cfg.Thing
	if thing == "" {
		thing = "live"
	}
	if !thingRE.MatchString(thing) {
		return nil, errors.New("harness: Config.Thing is not a plain directory name")
	}
	clock := cfg.Clock
	if clock == nil {
		clock = time.Now
	}
	homes, names := learnHomes(cfg.Homes, cfg.AccountNames)
	if len(homes) == 0 {
		return nil, errors.New("harness: no home directory could be learned, so the home-path rule cannot run")
	}
	return &Harness{root: root, thing: thing, clock: clock, scan: cfg.Scan, homes: homes, names: names}, nil
}

var (
	thingRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)
	slugRE  = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	extRE   = regexp.MustCompile(`^[a-z0-9]{1,8}$`)
)

// learnHomes returns the home-directory spellings (as given and after symbolic
// links are resolved, longest first) and the account names (each home's last
// segment, the current user's name, and any extras) this process can learn.
func learnHomes(extraHomes, extraNames []string) (homes, names []string) {
	var cands []string
	if d, err := os.UserHomeDir(); err == nil {
		cands = append(cands, d)
	}
	if u, err := user.Current(); err == nil {
		cands = append(cands, u.HomeDir)
		if n := u.Username; n != "" {
			if i := strings.LastIndex(n, `\`); i >= 0 {
				n = n[i+1:]
			}
			extraNames = append(extraNames, n)
		}
	}
	cands = append(cands, extraHomes...)
	seenH, seenN := map[string]bool{}, map[string]bool{}
	addHome := func(h string) {
		h = filepath.Clean(h)
		if h == "." || len(h) <= 1 || h == filepath.VolumeName(h)+string(filepath.Separator) || seenH[h] {
			return
		}
		seenH[h] = true
		homes = append(homes, h)
		if base := filepath.Base(h); base != "." && base != string(filepath.Separator) && base != "" {
			if !seenN[base] {
				seenN[base] = true
				names = append(names, base)
			}
		}
	}
	for _, c := range cands {
		if c == "" {
			continue
		}
		addHome(c)
		if ev, err := filepath.EvalSymlinks(c); err == nil {
			addHome(ev)
		}
	}
	for _, n := range extraNames {
		if n != "" && !seenN[n] {
			seenN[n] = true
			names = append(names, n)
		}
	}
	sort.SliceStable(homes, func(i, j int) bool { return len(homes[i]) > len(homes[j]) })
	return homes, names
}

// AddSecret registers a value the verbatim scan must never find in a record.
// kind labels it in a finding (it is not matched on). An empty value is ignored.
func (h *Harness) AddSecret(kind, value string) {
	if value == "" {
		return
	}
	if kind == "" {
		kind = kindOther
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.addLocked(kind, value)
}

func (h *Harness) addLocked(kind, value string) {
	for _, s := range h.secrets {
		if bytes.Equal(s.forms[0], []byte(value)) {
			return
		}
	}
	forms := [][]byte{[]byte(value)}
	add := func(f string) {
		for _, have := range forms {
			if string(have) == f {
				return
			}
		}
		forms = append(forms, []byte(f))
	}
	if q, err := json.Marshal(value); err == nil && len(q) >= 2 {
		add(string(q[1 : len(q)-1])) // the JSON-escaped body
	}
	add(strings.ReplaceAll(value, "/", `\/`))
	h.secrets = append(h.secrets, secret{kind: kind, forms: forms})
}

// secretKinds returns the kinds of every registered secret found verbatim in data.
func (h *Harness) secretKinds(data []byte) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var kinds []string
	for _, s := range h.secrets {
		for _, f := range s.forms {
			if bytes.Contains(data, f) {
				kinds = append(kinds, s.kind)
				break
			}
		}
	}
	return kinds
}

// Findings returns the kinds of finding in data, sorted and without
// duplicates: a registered secret verbatim, a surviving home directory or
// account name, and each pattern the injected content scan reports. name labels
// the data for the scan. A finding names a kind, never a value.
func (h *Harness) Findings(name string, data []byte) []string {
	set := map[string]bool{}
	for _, k := range h.secretKinds(data) {
		set[k] = true
	}
	for _, home := range h.homes {
		if bytes.Contains(data, []byte(home)) || bytes.Contains(data, []byte(strings.ReplaceAll(home, "/", `\/`))) {
			set[kindHome] = true
		}
	}
	for _, n := range h.names {
		if nameRE(n).Match(data) {
			set[kindUserName] = true
		}
	}
	for _, p := range h.scan(name, data) {
		set[kindScanned+p] = true
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Format keeps every fmt verb from walking the struct and its secrets.
func (*Harness) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, "harness.Harness") }

// String implements fmt.Stringer.
func (*Harness) String() string { return "harness.Harness" }

// GoString implements fmt.GoStringer.
func (*Harness) GoString() string { return "harness.Harness" }

// LogValue implements slog.LogValuer.
func (*Harness) LogValue() slog.Value { return slog.StringValue("harness.Harness") }

// MarshalJSON renders the type name only.
func (*Harness) MarshalJSON() ([]byte, error) { return []byte(`"harness.Harness"`), nil }

// MarshalText renders the type name only.
func (*Harness) MarshalText() ([]byte, error) { return []byte("harness.Harness"), nil }
