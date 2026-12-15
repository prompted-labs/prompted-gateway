package fp

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func sampleResult(t *testing.T) *Result {
	t.Helper()
	c := defaultCapture()
	return mustProject(t, c, c.build())
}

func mode(t *testing.T, p string) os.FileMode {
	t.Helper()
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Mode().Perm()
}

// TestWriteMakesTheCallersDirectoryAndTwoFiles: output goes to the caller's
// directory, created 0700, files 0600, the report beside the fixture.
func TestWriteMakesTheCallersDirectoryAndTwoFiles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("modes are POSIX")
	}
	res := sampleResult(t)
	dir := filepath.Join(t.TempDir(), "pgw-fixtures-test")
	fx, rp, err := Write(dir, "t1_hello", res)
	if err != nil {
		t.Fatal(err)
	}
	if mode(t, dir) != 0o700 || mode(t, fx) != 0o600 || mode(t, rp) != 0o600 {
		t.Errorf("modes: dir %v fixture %v report %v", mode(t, dir), mode(t, fx), mode(t, rp))
	}
	if filepath.Base(rp) != "t1_hello.projection_report.txt" || filepath.Dir(fx) != filepath.Dir(rp) {
		t.Errorf("report name or place: %s", rp)
	}
	got, _ := os.ReadFile(fx)
	rep, _ := os.ReadFile(rp)
	if !bytes.Equal(got, res.Fixture) || !bytes.Equal(rep, res.Report.Bytes()) {
		t.Error("the files do not hold the projection")
	}
	// Never overwritten; a failed second write leaves the first untouched and adds nothing.
	if _, _, err := Write(dir, "t1_hello", res); !errors.Is(err, ErrExists) {
		t.Errorf("second write: err=%v, want ErrExists", err)
	}
	after, _ := os.ReadFile(fx)
	if !bytes.Equal(after, res.Fixture) {
		t.Error("the first fixture changed")
	}
	// A report that exists blocks the pair, and the fixture of that attempt is removed.
	if err := os.WriteFile(filepath.Join(dir, "t2.projection_report.txt"), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Write(dir, "t2", res); !errors.Is(err, ErrExists) {
		t.Errorf("report exists: err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "t2")); !os.IsNotExist(err) {
		t.Error("a half-written pair was left behind")
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "t2.projection_report.txt")); string(b) != "keep" {
		t.Error("an existing report was overwritten")
	}
}

func TestWriteRefusesBadNamesAndBadDirectories(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("modes are POSIX")
	}
	res := sampleResult(t)
	base := t.TempDir()
	for _, name := range []string{"", "../x", "a/b", ".hidden", "x y", "n" + ReportSuffix, "x\x00y", string(bytes.Repeat([]byte("a"), 65))} {
		if _, _, err := Write(filepath.Join(base, "ok"), name, res); !errors.Is(err, ErrBadName) {
			t.Errorf("name %q: err=%v, want ErrBadName", name, err)
		}
	}
	if _, _, err := Write(filepath.Join(base, "ok"), "n", nil); err == nil {
		t.Error("a nil result was written")
	}
	// A directory open to group or other.
	open := filepath.Join(base, "open")
	if err := os.Mkdir(open, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(open, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Write(open, "n", res); !errors.Is(err, ErrDirMode) {
		t.Errorf("open directory: err=%v, want ErrDirMode", err)
	}
	if ents, _ := os.ReadDir(open); len(ents) != 0 {
		t.Error("something was written into a refused directory")
	}
	// A path that is a file.
	file := filepath.Join(base, "afile")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Write(file, "n", res); err == nil {
		t.Error("a file was accepted as a directory")
	}
	// Inside a repository tree, directly or through a symlink.
	repo := filepath.Join(base, "repo")
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	inside := filepath.Join(repo, "deep", "fixtures")
	if _, _, err := Write(inside, "n", res); !errors.Is(err, ErrInsideRepo) {
		t.Errorf("inside a repository: err=%v, want ErrInsideRepo", err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(filepath.Join(repo, "deep"), link); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Write(link, "n", res); !errors.Is(err, ErrInsideRepo) {
		t.Errorf("through a symlink: err=%v, want ErrInsideRepo", err)
	}
	// A repository's own .git file (a worktree) counts too.
	wt := filepath.Join(base, "wt")
	if err := os.Mkdir(wt, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt, ".git"), []byte("gitdir: elsewhere"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Write(filepath.Join(wt, "f"), "n", res); !errors.Is(err, ErrInsideRepo) {
		t.Errorf("inside a worktree: err=%v, want ErrInsideRepo", err)
	}
}

// TestScratchIsPrivateOutsideTheRepoAndRemoved: a scratch directory is private,
// outside the repository, and removed on Close.
func TestScratchIsPrivateOutsideTheRepoAndRemoved(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("modes are POSIX")
	}
	sc, err := NewScratch()
	if err != nil {
		t.Fatal(err)
	}
	dir := sc.Dir()
	if mode(t, dir) != 0o700 {
		t.Errorf("scratch mode %v, want 0700", mode(t, dir))
	}
	p, err := sc.WriteRaw("raw_t1", []byte("event: x\n\n"))
	if err != nil {
		t.Fatal(err)
	}
	if mode(t, p) != 0o600 {
		t.Errorf("raw mode %v", mode(t, p))
	}
	if _, err := sc.WriteRaw("raw_t1", nil); !errors.Is(err, ErrExists) {
		t.Errorf("raw overwrite: %v", err)
	}
	if _, err := sc.WriteRaw("../x", nil); !errors.Is(err, ErrBadName) {
		t.Errorf("raw name: %v", err)
	}
	if err := sc.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Error("Close left the directory behind")
	}

	// A temporary directory inside a repository tree is refused and nothing is left.
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	tmp := filepath.Join(root, "tmp")
	if err := os.Mkdir(tmp, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", tmp)
	if _, err := NewScratch(); !errors.Is(err, ErrInsideRepo) {
		t.Errorf("scratch in a repository: err=%v, want ErrInsideRepo", err)
	}
	if ents, _ := os.ReadDir(tmp); len(ents) != 0 {
		t.Errorf("a refused scratch directory was left: %d entries", len(ents))
	}
}

// TestProjectFileRoundTripThroughScratch: the raw capture is spooled to a private
// scratch directory deferred for removal, projected, and only the projection and
// its report reach the output directory.
func TestProjectFileRoundTripThroughScratch(t *testing.T) {
	c := defaultCapture()
	sc, err := NewScratch()
	if err != nil {
		t.Fatal(err)
	}
	defer sc.Close()
	raw, err := sc.WriteRaw("raw_cap", c.build())
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "fixtures")
	fx, rp, err := ProjectFile(Config{ArgKeys: c.argKeys()}, raw, out, "t1")
	if err != nil {
		t.Fatal(err)
	}
	want := mustProject(t, c, c.build())
	got, _ := os.ReadFile(fx)
	if !bytes.Equal(got, want.Fixture) {
		t.Error("ProjectFile and Project disagree")
	}
	ents, _ := os.ReadDir(out)
	if len(ents) != 2 {
		t.Errorf("output directory holds %d files, want the fixture and its report", len(ents))
	}
	if b, _ := os.ReadFile(raw); !bytes.Contains(b, []byte("SENTINEL")) {
		t.Error("the scratch capture is not the raw one")
	}
	_ = rp
	if _, _, err := ProjectFile(Config{}, filepath.Join(sc.Dir(), "missing"), out, "t2"); err == nil {
		t.Error("a missing capture was accepted")
	}
}
