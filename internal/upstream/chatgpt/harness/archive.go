package harness

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strconv"
)

// maxNameTries bounds the search for a free name when several archives share a
// second and a slug.
const maxNameTries = 1000

// Archive writes data as <thing>/<YYYY-MM-DD>/<HHMMSSZ>_<slug>.<ext> (UTC)
// under the archive directory the live runner writes to (test-output under the
// root), never overwriting: a name taken in the same second gets a numeric
// suffix on the slug. Before writing it redacts (Redact). After writing it reads
// the file back and runs Findings on what is on disk; on any finding it removes
// the file and returns a *LeakError. It returns the repository-relative path
// of the file it kept.
func (h *Harness) Archive(slug, ext string, data []byte) (string, error) {
	if !slugRE.MatchString(slug) {
		return "", errors.New("harness: the slug is not a plain lower-case name")
	}
	if !extRE.MatchString(ext) {
		return "", errors.New("harness: the extension is not a plain lower-case name")
	}
	now := h.clock().UTC()
	dirRel := path.Join("test-output", h.thing, now.Format("2006-01-02"))
	dir := filepath.Join(h.root, filepath.FromSlash(dirRel))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("harness: creating the archive directory: %w", err)
	}
	body := h.Redact(data)
	for n := 1; n <= maxNameTries; n++ {
		name := now.Format("150405Z") + "_" + slug
		if n > 1 {
			name += "-" + strconv.Itoa(n)
		}
		name += "." + ext
		rel := path.Join(dirRel, name)
		full := filepath.Join(dir, name)
		f, err := os.OpenFile(full, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("harness: creating %s: %w", rel, err)
		}
		_, werr := f.Write(body)
		cerr := f.Close()
		if werr != nil || cerr != nil {
			_ = os.Remove(full)
			return "", fmt.Errorf("harness: writing %s failed", rel)
		}
		return rel, h.verify(rel, full)
	}
	return "", errors.New("harness: no free archive name in this second")
}

// verify reads the file back and removes it when anything is found in it.
func (h *Harness) verify(rel, full string) error {
	back, err := os.ReadFile(full)
	if err != nil {
		_ = os.Remove(full)
		return fmt.Errorf("harness: reading %s back failed; the file was removed", rel)
	}
	kinds := h.Findings(rel, back)
	if len(kinds) == 0 {
		return nil
	}
	rerr := os.Remove(full)
	return &LeakError{Path: rel, Kinds: kinds, Removed: rerr == nil}
}

// ArchiveText archives text under the .log extension (stderr captures, notes).
func (h *Harness) ArchiveText(slug string, text []byte) (string, error) {
	return h.Archive(slug, "log", text)
}

// AuthorizedViaOperator is the authorization statement evidence records carry:
// it says the live run was started with the operator's explicit opt-in, which is
// what permits the store to be used for it.
const AuthorizedViaOperator = "operator"

// Evidence is an evidence record: it states how the run was authorized and how
// many requests it made, and attests the store's state. It carries no payload
// and no account data.
type Evidence struct {
	// Route names the route the record belongs to ("chatgpt", "ollama").
	Route string
	// AuthorizedVia is the authorization statement, AuthorizedViaOperator for a
	// ChatGPT run.
	AuthorizedVia string
	// Requests is the number of upstream requests the run made.
	Requests int
	// StoreBefore and StoreAfter are the store's state around the run.
	StoreBefore, StoreAfter *StoreAttestation
	// CodexNotRunAttested is the record that the Codex CLI was not run
	// during the window. Without it a changed store is inconclusive, not a
	// failure.
	CodexNotRunAttested bool
}

// Verdict judges the store attestation: "not-recorded" without both states,
// "unchanged" when hash and mtime match, "changed" when they differ and
// it is attested that Codex did not run, otherwise "inconclusive".
func (e Evidence) Verdict() string {
	switch {
	case e.StoreBefore == nil || e.StoreAfter == nil:
		return "not-recorded"
	case e.StoreBefore.SHA256 == e.StoreAfter.SHA256 && e.StoreBefore.MTime.Equal(e.StoreAfter.MTime):
		return "unchanged"
	case e.CodexNotRunAttested:
		return "changed"
	default:
		return "inconclusive"
	}
}

// evidenceRecord is the JSON shape of an archived Evidence.
type evidenceRecord struct {
	Route               string            `json:"route"`
	AuthorizedVia       string            `json:"authorized_via"`
	Requests            int               `json:"requests"`
	StoreBefore         *StoreAttestation `json:"store_before,omitempty"`
	StoreAfter          *StoreAttestation `json:"store_after,omitempty"`
	CodexNotRunAttested bool              `json:"codex_not_run_attested"`
	StoreVerdict        string            `json:"store_verdict"`
}

// ArchiveEvidence archives ev as JSON through Archive.
func (h *Harness) ArchiveEvidence(slug string, ev Evidence) (string, error) {
	b, err := json.MarshalIndent(evidenceRecord{
		Route: ev.Route, AuthorizedVia: ev.AuthorizedVia, Requests: ev.Requests,
		StoreBefore: ev.StoreBefore, StoreAfter: ev.StoreAfter,
		CodexNotRunAttested: ev.CodexNotRunAttested, StoreVerdict: ev.Verdict(),
	}, "", "  ")
	if err != nil {
		return "", err
	}
	return h.Archive(slug, "json", append(b, '\n'))
}
