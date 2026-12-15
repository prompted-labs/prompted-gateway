package harness

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// maxCheckBytes bounds one file read in check mode. A file over it is an error.
const maxCheckBytes = 256 << 20

// CheckResult is the outcome for one file in check mode.
type CheckResult struct {
	// Path is the repository-relative path.
	Path string
	// Cleaned says the harness rewrote the file with its redactions applied.
	Cleaned bool
	// Findings are the kinds of finding left in the file, as Findings reports
	// them (a kind, never a value). Empty means the file is clean.
	Findings []string
}

// CheckError reports the files check mode refused. It names paths and kinds.
type CheckError struct {
	Files []CheckResult
}

func (e *CheckError) Error() string {
	var parts []string
	for _, f := range e.Files {
		parts = append(parts, f.Path+": "+strings.Join(f.Findings, ", "))
	}
	return "harness: check mode refused " + fmt.Sprint(len(e.Files)) + " file(s): " + strings.Join(parts, "; ")
}

// Is makes errors.Is(err, ErrLeak) true.
func (e *CheckError) Is(target error) bool { return target == ErrLeak }

// Check applies the harness's scans to files archived by other means (Claude
// Code transcripts captured for the live test run, container log
// captures). paths are files or directories under the root.
//
// For each file it first looks for the registered secrets verbatim in the file
// as it is. A verbatim hit is a leak even though cleaning could mask it, so
// the file is reported and left exactly as found (the harness did not write it
// and does not remove it). Otherwise, with clean set, it rewrites the file with
// Redact applied (home directory to a tilde and so on), through a temporary
// file and a rename that keep the mode. Either way it then runs Findings on the
// file's content. The returned error is a *CheckError when any file has a
// finding; the results are returned regardless.
func (h *Harness) Check(paths []string, clean bool) ([]CheckResult, error) {
	files, err := h.checkFiles(paths)
	if err != nil {
		return nil, err
	}
	var results []CheckResult
	var bad []CheckResult
	for _, rel := range files {
		res, err := h.checkOne(rel, clean)
		if err != nil {
			return results, err
		}
		results = append(results, res)
		if len(res.Findings) > 0 {
			bad = append(bad, res)
		}
	}
	if len(bad) > 0 {
		return results, &CheckError{Files: bad}
	}
	return results, nil
}

func (h *Harness) checkOne(rel string, clean bool) (CheckResult, error) {
	full := filepath.Join(h.root, filepath.FromSlash(rel))
	fi, err := os.Stat(full)
	if err != nil {
		return CheckResult{}, fmt.Errorf("harness: %s: %w", rel, err)
	}
	if fi.Size() > maxCheckBytes {
		return CheckResult{}, fmt.Errorf("harness: %s is over the %d byte bound", rel, int64(maxCheckBytes))
	}
	data, err := os.ReadFile(full)
	if err != nil {
		return CheckResult{}, fmt.Errorf("harness: reading %s: %w", rel, err)
	}
	res := CheckResult{Path: rel}
	if kinds := h.secretKinds(data); len(kinds) > 0 {
		res.Findings = h.Findings(rel, data)
		return res, nil
	}
	if clean {
		cleaned := h.Redact(data)
		if !bytes.Equal(cleaned, data) {
			if err := rewrite(full, cleaned, fi.Mode().Perm()); err != nil {
				return res, fmt.Errorf("harness: rewriting %s failed", rel)
			}
			res.Cleaned = true
		}
		data = cleaned
	}
	res.Findings = h.Findings(rel, data)
	return res, nil
}

// rewrite replaces the file at full with data, through a temporary file in the
// same directory and a rename, keeping perm.
func rewrite(full string, data []byte, perm fs.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(full), ".harness-check-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(name)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(name, perm); err != nil {
		return err
	}
	if err := os.Rename(name, full); err != nil {
		return err
	}
	ok = true
	return nil
}

// checkFiles resolves paths to regular files strictly under the root (after
// symbolic links in the root itself are resolved). A path outside the root, a
// missing path, or a path that is a link out of the root is an error; a link
// met while walking a directory is skipped, never followed.
func (h *Harness) checkFiles(paths []string) ([]string, error) {
	if len(paths) == 0 {
		return nil, errors.New("harness: check mode needs at least one path")
	}
	realRoot, err := filepath.EvalSymlinks(h.root)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var out []string
	add := func(full string) error {
		rel, err := filepath.Rel(realRoot, full)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return fmt.Errorf("harness: %s is not under the root", filepath.Base(full))
		}
		rel = filepath.ToSlash(rel)
		if !seen[rel] {
			seen[rel] = true
			out = append(out, rel)
		}
		return nil
	}
	for _, p := range paths {
		if !filepath.IsAbs(p) {
			p = filepath.Join(h.root, p)
		}
		given := p
		p, err := filepath.EvalSymlinks(p)
		if err != nil {
			return nil, fmt.Errorf("harness: check path %q: %w", filepath.Base(given), err)
		}
		fi, err := os.Lstat(p)
		if err != nil {
			return nil, err
		}
		switch {
		case fi.Mode().IsRegular():
			if err := add(p); err != nil {
				return nil, err
			}
		case fi.IsDir():
			if rel, err := filepath.Rel(realRoot, p); err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return nil, errors.New("harness: a check directory is not under the root")
			}
			err := filepath.WalkDir(p, func(fp string, d fs.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if d.Type().IsRegular() {
					return add(fp)
				}
				return nil
			})
			if err != nil {
				return nil, err
			}
		default:
			return nil, errors.New("harness: a check path is not a regular file or directory")
		}
	}
	sort.Strings(out)
	return out, nil
}
