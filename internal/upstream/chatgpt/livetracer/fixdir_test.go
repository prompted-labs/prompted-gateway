//go:build live

package livetracer

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// The fixture directory rules. The fixtures hold projected captures; they are
// never committed, so the directory must be a private place that no tool of the
// repository can pick up:
//
//   - an absolute, clean path;
//   - outside the repository and outside every git working tree: neither path
//     contains the other, and no ancestor of the directory holds a .git entry
//     (both resolved with symbolic links evaluated);
//   - the final path element is not a symbolic link;
//   - created with mode 0700 when absent; when present it must be a directory with
//     mode 0700, owned by the caller (fp.Write checks the owner again) and empty.
//
// The files are then written by fp.Write: created exclusively, mode 0600, never
// overwritten. A refusal carries a fixed word and no path.

// errFixDir is the fixed error of a refused directory.
var errFixDir = errors.New("live: the fixture directory is not acceptable")

// checkLiveFixDir validates dir against the rules above and creates it when it is
// absent. repoRoot is the repository root. It returns the resolved directory.
func checkLiveFixDir(dir, repoRoot string) (string, error) {
	if dir == "" || !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
		return "", errFixDir
	}
	repo, err := filepath.EvalSymlinks(repoRoot)
	if err != nil {
		return "", errFixDir
	}
	fi, err := os.Lstat(dir)
	switch {
	case err == nil:
		if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() || fi.Mode().Perm() != 0o700 {
			return "", errFixDir
		}
	case os.IsNotExist(err):
		// Resolve the nearest existing ancestor now, so the containment and .git
		// checks run before anything is created.
		if err := liveCheckPlace(dir, repo, true); err != nil {
			return "", err
		}
		if err := os.Mkdir(dir, 0o700); err != nil {
			return "", errFixDir
		}
		if fi, err := os.Lstat(dir); err != nil || fi.Mode().Perm() != 0o700 {
			return "", errFixDir
		}
	default:
		return "", errFixDir
	}
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", errFixDir
	}
	if err := liveCheckPlace(real, repo, false); err != nil {
		return "", err
	}
	ents, err := os.ReadDir(real)
	if err != nil || len(ents) != 0 {
		return "", errFixDir
	}
	return real, nil
}

// liveCheckPlace refuses a directory inside the repository, a directory that
// contains the repository, and one with a .git entry in any ancestor (or itself).
// With pending set the directory does not exist yet: its nearest existing
// ancestor is resolved and the rest of the path is appended unresolved.
func liveCheckPlace(dir, repo string, pending bool) error {
	path := dir
	if pending {
		anc, rest := dir, ""
		for {
			if _, err := os.Lstat(anc); err == nil {
				break
			}
			parent := filepath.Dir(anc)
			if parent == anc {
				return errFixDir
			}
			rest = filepath.Join(filepath.Base(anc), rest)
			anc = parent
		}
		real, err := filepath.EvalSymlinks(anc)
		if err != nil {
			return errFixDir
		}
		path = filepath.Join(real, rest)
	}
	if liveWithin(path, repo) || liveWithin(repo, path) {
		return errFixDir
	}
	for d := path; ; d = filepath.Dir(d) {
		if _, err := os.Lstat(filepath.Join(d, ".git")); err == nil {
			return errFixDir
		}
		if filepath.Dir(d) == d {
			break
		}
	}
	return nil
}

// liveWithin reports whether path is dir itself or lies under it.
func liveWithin(path, dir string) bool {
	if path == dir {
		return true
	}
	return strings.HasPrefix(path, strings.TrimSuffix(dir, string(filepath.Separator))+string(filepath.Separator))
}
