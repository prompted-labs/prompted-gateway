package gates

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

// The content-scan engine: the `content-scan` column of the credential coverage
// matrix (coverage.go). The pattern table (ContentScanPatterns), the key layer
// (ContentKeyLayer) and the matrix cells live in scan_patterns.go and
// coverage.go; this file is the engine that applies them to files, and the scope
// rule that says which files.
//
// Scope: docs/, testdata/ at every depth and extension, .env.example and
// aliases.example.json. It is a second, stricter layer over the files the
// secret scan also reads: it adds the bearer-token, authorization-header, API
// key, account id and email patterns and the credential-bearing key layer, so
// example config, documentation and captured fixtures cannot carry a credential
// shape the secret scan's narrower patterns would pass.
//
// Fail closed: a file is scanned whole whatever its bytes are (no binary skip),
// a path that does not exist is an error, and a path outside the root is an
// error. Match-level exclusion is the pattern table's: only a hit whose own
// value is a placeholder or carries the synthetic marker is dropped.

// ContentScanHit is one content-scan finding. Like a secret-scan hit it is
// reported by place, pattern and a masked prefix, never the matched text.
type ContentScanHit = SecretScanHit

// cscanMaxFileBytes bounds one file read, so a hostile or runaway file cannot
// exhaust memory. A file over the bound is an error, not a skip.
const cscanMaxFileBytes = 256 << 20

// cscanScopeDirs are the top-level directories whose every file is in scope.
var cscanScopeDirs = map[string]bool{"docs": true}

// cscanScopeFiles are the root files in scope.
var cscanScopeFiles = map[string]bool{".env.example": true, "aliases.example.json": true}

// ContentScanInScope says whether the slash-separated, repository-relative
// path rel is in the default content-scan scope.
func ContentScanInScope(rel string) bool {
	rel = filepath.ToSlash(rel)
	if rel == "" || strings.HasPrefix(rel, "/") {
		return false
	}
	parts := strings.Split(rel, "/")
	for _, p := range parts {
		if p == ".." {
			return false
		}
	}
	if len(parts) == 1 {
		return cscanScopeFiles[parts[0]]
	}
	if cscanScopeDirs[parts[0]] {
		return true
	}
	for _, p := range parts[:len(parts)-1] {
		if p == "testdata" {
			return true
		}
	}
	return false
}

// cscanLine applies the content-scan value layer and key layer to one line and
// returns, for each hit, the pattern name and the masked text.
func cscanLine(line string) (names, masked []string) {
	for _, p := range ContentScanPatterns() {
		for _, m := range p.Find(line, ConsumerContentScan) {
			names = append(names, p.Name)
			masked = append(masked, mask(m))
		}
	}
	for _, k := range ContentKeyLayer(line) {
		names = append(names, KeyLayerName)
		masked = append(masked, fmt.Sprintf("key %q", k))
	}
	return names, masked
}

// ContentScanBytes applies the content-scan column to data, labelled file in
// the hits. Every line is scanned, whatever the bytes are.
func ContentScanBytes(file string, data []byte) []ContentScanHit {
	var hits []ContentScanHit
	for i, line := range strings.Split(string(data), "\n") {
		line = strings.TrimRight(line, "\r")
		names, masked := cscanLine(line)
		for j := range names {
			hits = append(hits, ContentScanHit{File: file, N: i + 1, Pattern: names[j], Masked: masked[j]})
		}
	}
	return hits
}

// ContentScanPatternNames returns the distinct pattern names ContentScanBytes
// reports on data, sorted. It is for callers that must not carry the matched
// text at all.
func ContentScanPatternNames(data []byte) []string {
	seen := map[string]bool{}
	for _, h := range ContentScanBytes("", data) {
		seen[h.Pattern] = true
	}
	out := make([]string, 0, len(seen))
	for n := range seen {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// RunContentScan scans paths (files or directories, repository-relative or
// absolute under root; directories are walked) at every extension. With no
// paths it scans every file git tracks or would track that is in the default
// scope (ContentScanInScope). Hits are returned sorted by file and line.
func RunContentScan(root string, paths []string) ([]ContentScanHit, error) {
	files, err := cscanFiles(root, paths)
	if err != nil {
		return nil, err
	}
	var hits []ContentScanHit
	err = cscanScanFiles(root, files, func(_ string, _ []byte, fileHits []ContentScanHit) {
		hits = append(hits, fileHits...)
	})
	if err != nil {
		return nil, err
	}
	sortHits(hits)
	return hits, nil
}

// cscanScanFiles is the per-file loop: for each file it checks the size bound,
// reads it whole and scans it, and hands fn the file's bytes and its raw hits.
func cscanScanFiles(root string, files []string, fn func(rel string, data []byte, hits []ContentScanHit)) error {
	for _, rel := range files {
		full := filepath.Join(root, filepath.FromSlash(rel))
		fi, err := os.Stat(full)
		if err != nil {
			return err
		}
		if fi.Size() > cscanMaxFileBytes {
			return fmt.Errorf("gates: content-scan: %s is over the %d byte bound", rel, int64(cscanMaxFileBytes))
		}
		data, err := os.ReadFile(full)
		if err != nil {
			return err
		}
		fn(rel, data, ContentScanBytes(rel, data))
	}
	return nil
}

// cscanFiles resolves the scan population: the regular files under paths, or
// the default scope when paths is empty.
func cscanFiles(root string, paths []string) ([]string, error) {
	if len(paths) == 0 {
		var all []string
		var err error
		if HasGit(root) {
			all, err = gitFiles(root)
		} else {
			all, err = walkFiles(root)
		}
		if err != nil {
			return nil, err
		}
		var out []string
		for _, rel := range all {
			if !ContentScanInScope(rel) {
				continue
			}
			if fi, err := os.Lstat(filepath.Join(root, filepath.FromSlash(rel))); err == nil && fi.Mode().IsRegular() {
				out = append(out, rel)
			}
		}
		sort.Strings(out)
		return out, nil
	}
	seen := map[string]bool{}
	var out []string
	add := func(rel string) {
		if !seen[rel] {
			seen[rel] = true
			out = append(out, rel)
		}
	}
	for _, p := range paths {
		rel, err := cscanRel(root, p)
		if err != nil {
			return nil, err
		}
		full := filepath.Join(root, filepath.FromSlash(rel))
		fi, err := os.Lstat(full)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil, fmt.Errorf("gates: content-scan: %s does not exist", rel)
			}
			return nil, err
		}
		switch {
		case fi.Mode().IsRegular():
			add(rel)
		case fi.IsDir():
			err := filepath.WalkDir(full, func(fp string, d fs.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if d.IsDir() && d.Name() == ".git" {
					return filepath.SkipDir
				}
				if d.Type().IsRegular() {
					r, err := filepath.Rel(root, fp)
					if err != nil {
						return err
					}
					add(filepath.ToSlash(r))
				}
				return nil
			})
			if err != nil {
				return nil, err
			}
		}
		// A symbolic link or other special file is not scanned: it holds no
		// bytes of its own, and following one could leave the root.
	}
	sort.Strings(out)
	return out, nil
}

// cscanRel turns p into a clean slash-separated path under root, or an error
// when it names a place outside root.
func cscanRel(root, p string) (string, error) {
	if filepath.IsAbs(p) {
		r, err := filepath.Rel(root, p)
		if err != nil {
			return "", err
		}
		p = r
	}
	p = path.Clean(filepath.ToSlash(p))
	if p == ".." || strings.HasPrefix(p, "../") || p == "." {
		return "", fmt.Errorf("gates: content-scan: path %q is not under the root", p)
	}
	return p, nil
}
