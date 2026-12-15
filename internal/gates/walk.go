package gates

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// FindRoot returns the nearest ancestor of start (inclusive) that holds go.mod.
func FindRoot(start string) (string, error) {
	dir, err := filepath.Abs(start)
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errors.New("gates: no go.mod above " + start)
		}
		dir = parent
	}
}

// HasGit reports whether root is a git checkout or worktree (.git is a
// directory or a file).
func HasGit(root string) bool {
	_, err := os.Stat(filepath.Join(root, ".git"))
	return err == nil
}

// Population returns the sorted, slash-separated, repository-relative files a
// gate scans: every regular file git tracks or would track (not ignored) under
// root. When root has no .git, it walks the directory instead, skipping .git.
// Files that no longer exist are dropped.
func Population(root string) ([]string, error) {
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
	out := all[:0]
	for _, rel := range all {
		fi, err := os.Lstat(filepath.Join(root, filepath.FromSlash(rel)))
		if err != nil || !fi.Mode().IsRegular() {
			continue
		}
		out = append(out, rel)
	}
	sort.Strings(out)
	return out, nil
}

func gitFiles(root string) ([]string, error) {
	cmd := exec.Command("git", "-C", root, "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	b, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("gates: git ls-files: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	seen := map[string]bool{}
	var files []string
	for _, f := range strings.Split(string(b), "\x00") {
		if f != "" && !seen[f] {
			seen[f] = true
			files = append(files, f)
		}
	}
	return files, nil
}

func walkFiles(root string) ([]string, error) {
	var files []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && d.Name() == ".git" {
			return filepath.SkipDir
		}
		if d.Type().IsRegular() {
			rel, err := filepath.Rel(root, p)
			if err != nil {
				return err
			}
			files = append(files, filepath.ToSlash(rel))
		}
		return nil
	})
	return files, err
}

// Line is one line of one scanned file.
type Line struct {
	File string // slash-separated, repository-relative
	N    int    // 1-based
	Text string
}

// Walk calls fn for every line of every text file in files (paths relative to
// root). Binary files (a NUL in the first 8 KiB) are skipped. Walk stops at the
// first error from fn or from reading.
func Walk(root string, files []string, fn func(Line) error) error {
	for _, rel := range files {
		if err := walkFile(root, rel, fn); err != nil {
			return err
		}
	}
	return nil
}

func walkFile(root, rel string, fn func(Line) error) error {
	f, err := os.Open(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 64*1024)
	head, _ := r.Peek(8192)
	if bytes.IndexByte(head, 0) >= 0 {
		return nil
	}
	for n := 1; ; n++ {
		text, err := r.ReadString('\n')
		if len(text) > 0 {
			if ferr := fn(Line{File: rel, N: n, Text: strings.TrimRight(text, "\r\n")}); ferr != nil {
				return ferr
			}
		}
		if err != nil {
			return nil
		}
	}
}

// Hit is one line that matched a gate pattern.
type Hit struct {
	File      string
	N         int
	Text      string
	Allowance string // empty when the hit is not allowed; otherwise the allowance name
}

func (h Hit) String() string {
	s := fmt.Sprintf("%s:%d: %s", h.File, h.N, strings.TrimSpace(h.Text))
	if h.Allowance != "" {
		s += " [allowed: " + h.Allowance + "]"
	}
	return s
}

// Scan returns every line in the population of root that matches re. It is the
// primitive the gates build on, and the way a test asserts that a gate's own
// source carries no watched token.
func Scan(root string, re *regexp.Regexp) ([]Hit, error) {
	files, err := Population(root)
	if err != nil {
		return nil, err
	}
	var hits []Hit
	err = Walk(root, files, func(l Line) error {
		if re.MatchString(l.Text) {
			hits = append(hits, Hit{File: l.File, N: l.N, Text: l.Text})
		}
		return nil
	})
	return hits, err
}
