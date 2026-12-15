package fp

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Errors of the file side. The texts are fixed and hold no path.
var (
	ErrBadName    = errors.New("fp: the fixture name is not allowed")
	ErrDirMode    = errors.New("fp: the directory is open to group or other")
	ErrDirOwner   = errors.New("fp: the directory is not owned by the current user")
	ErrInsideRepo = errors.New("fp: the directory is inside a repository tree")
	ErrNotDir     = errors.New("fp: the path is not a directory")
	ErrExists     = errors.New("fp: a file of that name already exists")
)

// ReportSuffix is appended to the fixture name to name its report.
const ReportSuffix = ".projection_report.txt"

var fixtureNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)

// checkDir verifies that dir exists, is a directory, is closed to group and other,
// is owned by the current user and lies outside any repository tree (no ancestor,
// after symlinks are resolved, holds a ".git" entry). It returns the resolved path.
func checkDir(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", ErrNotDir
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", ErrNotDir
	}
	info, err := os.Stat(real)
	if err != nil || !info.IsDir() {
		return "", ErrNotDir
	}
	if info.Mode().Perm()&0o077 != 0 {
		return "", ErrDirMode
	}
	if !ownedByCurrentUser(info) {
		return "", ErrDirOwner
	}
	for d := real; ; d = filepath.Dir(d) {
		if _, err := os.Lstat(filepath.Join(d, ".git")); err == nil {
			return "", ErrInsideRepo
		}
		if filepath.Dir(d) == d {
			break
		}
	}
	return real, nil
}

// Write stores a projection in dir as two files: the fixture under name, and its
// names-only report under name plus ReportSuffix. Both are mode 0600 and created
// exclusively, so nothing is overwritten. dir is created with mode 0700 when it
// does not exist; an existing one must pass the checks of checkDir. The report is
// never committed or copied to testdata/.
func Write(dir, name string, r *Result) (fixturePath, reportPath string, err error) {
	if !fixtureNameRE.MatchString(name) || strings.HasSuffix(name, ReportSuffix) {
		return "", "", ErrBadName
	}
	if r == nil {
		return "", "", ErrMalformed
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", "", errors.New("fp: cannot create the directory")
	}
	real, err := checkDir(dir)
	if err != nil {
		return "", "", err
	}
	fixturePath, reportPath = filepath.Join(real, name), filepath.Join(real, name+ReportSuffix)
	var made []string
	fail := func(e error) (string, string, error) {
		for _, p := range made {
			_ = os.Remove(p)
		}
		return "", "", e
	}
	for _, f := range []struct {
		path string
		data []byte
	}{{fixturePath, r.Fixture}, {reportPath, r.Report.Bytes()}} {
		h, err := os.OpenFile(f.path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			if os.IsExist(err) {
				return fail(ErrExists)
			}
			return fail(errors.New("fp: cannot create the file"))
		}
		made = append(made, f.path)
		_, werr := h.Write(f.data)
		cerr := h.Close()
		if werr != nil || cerr != nil {
			return fail(errors.New("fp: cannot write the file"))
		}
	}
	return fixturePath, reportPath, nil
}

// Scratch is a scratch directory for a raw capture, for a caller that wants one
// (raw captures are held in process memory by default). It is created by
// os.MkdirTemp, verified to be mode 0700, owned by the current user and outside
// any repository tree, and removed by Close.
type Scratch struct{ dir string }

// NewScratch makes the directory or fails closed, leaving nothing behind.
func NewScratch() (*Scratch, error) {
	d, err := os.MkdirTemp("", "pgw-fp-scratch-")
	if err != nil {
		return nil, errors.New("fp: cannot make the scratch directory")
	}
	real, err := checkDir(d)
	if err != nil {
		_ = os.RemoveAll(d)
		return nil, err
	}
	return &Scratch{dir: real}, nil
}

// Dir is the scratch directory.
func (s *Scratch) Dir() string { return s.dir }

// WriteRaw stores raw as name in the scratch directory (mode 0600, exclusive) and
// returns its path.
func (s *Scratch) WriteRaw(name string, raw []byte) (string, error) {
	if !fixtureNameRE.MatchString(name) {
		return "", ErrBadName
	}
	p := filepath.Join(s.dir, name)
	h, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", ErrExists
	}
	_, werr := h.Write(raw)
	if cerr := h.Close(); werr != nil || cerr != nil {
		_ = os.Remove(p)
		return "", errors.New("fp: cannot write the file")
	}
	return p, nil
}

// Close removes the directory and everything in it. Callers defer it.
func (s *Scratch) Close() error { return os.RemoveAll(s.dir) }

// ProjectFile reads the raw capture at rawPath, projects it with cfg and writes the
// pair of files to outDir under name (see Write).
func ProjectFile(cfg Config, rawPath, outDir, name string) (fixturePath, reportPath string, err error) {
	raw, err := os.ReadFile(rawPath)
	if err != nil {
		return "", "", errors.New("fp: cannot read the capture")
	}
	res, err := New(cfg).Project(raw)
	if err != nil {
		return "", "", err
	}
	return Write(outDir, name, res)
}
