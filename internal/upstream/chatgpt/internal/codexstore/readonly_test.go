package codexstore

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"reflect"
	"sort"
	"testing"
	"time"
)

// dirState captures what a write would change: the file bytes and mtime, the
// directory's own mtime, and the listing with modes, sizes and mtimes.
type dirState struct {
	content   []byte
	fileMTime time.Time
	dirMTime  time.Time
	listing   []string
}

func capture(t *testing.T, f *fixture) dirState {
	t.Helper()
	b, err := os.ReadFile(f.path())
	if err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(f.path())
	if err != nil {
		t.Fatal(err)
	}
	di, err := os.Stat(f.dir)
	if err != nil {
		t.Fatal(err)
	}
	ents, err := os.ReadDir(f.dir)
	if err != nil {
		t.Fatal(err)
	}
	var list []string
	for _, e := range ents {
		i, err := e.Info()
		if err != nil {
			t.Fatal(err)
		}
		list = append(list, e.Name()+" "+i.Mode().String()+" "+i.ModTime().String())
	}
	sort.Strings(list)
	return dirState{content: b, fileMTime: fi.ModTime(), dirMTime: di.ModTime(), listing: list}
}

// A store at 0400 inside a 0500 directory is byte-, mtime- and
// listing-identical after load, proactive re-read, forced 401 re-read and retry.
// The reader needs no write to succeed and leaves no temp or lock file.
func TestReadOnlyEvidence(t *testing.T) {
	f := newFixture(t)
	f.put(storeDoc(fakeToken("ro", inFuture(4*time.Minute)), fakeAccount("ro")), 0o400) // inside the proactive window
	if err := os.Chmod(f.dir, 0o500); err != nil {
		t.Fatal(err)
	}
	before := capture(t, f)
	opens := countOpens(t)

	s, clk := openFixture(t) // load
	st := &stub{reply: always(401)}
	ctx := context.Background()
	if _, err := s.Do(ctx, buildReq(t), st.send); !errors.Is(err, ErrStoreExpired) { // proactive re-read, then a forced 401 re-read
		t.Fatalf("got %v", err)
	}
	clk.advance(rereadFloor + time.Second)
	if _, err := s.Do(ctx, buildReq(t), st.send); !errors.Is(err, ErrStoreExpired) { // after the floor: another forced re-read
		t.Fatalf("got %v", err)
	}
	if opens.Load() < 3 {
		t.Fatalf("only %d opens: the re-read paths did not run", opens.Load())
	}
	after := capture(t, f)
	if !bytes.Equal(before.content, after.content) || !before.fileMTime.Equal(after.fileMTime) ||
		!before.dirMTime.Equal(after.dirMTime) || !reflect.DeepEqual(before.listing, after.listing) {
		t.Errorf("the store directory changed:\nbefore %+v\nafter  %+v", before, after)
	}
}

// The same flow, with a changed token on disk: the retry succeeds and the
// directory is still untouched (the token swap is in memory only).
func TestRetrySucceedsWithoutWriting(t *testing.T) {
	f := newFixture(t)
	oldTok, newTok := fakeToken("r1", inFuture(time.Hour)), fakeToken("r2", inFuture(time.Hour))
	f.put(storeDoc(oldTok, fakeAccount("r")), 0o400)
	if err := os.Chmod(f.dir, 0o500); err != nil {
		t.Fatal(err)
	}
	s, _ := openFixture(t)
	// the "user" refreshes the login out of band (the test is not the gateway)
	if err := os.Chmod(f.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	f.put(storeDoc(newTok, fakeAccount("r")), 0o400)
	if err := os.Chmod(f.dir, 0o500); err != nil {
		t.Fatal(err)
	}
	before := capture(t, f)
	st := &stub{reply: func(n int, r *http.Request) int {
		if r.Header.Get(authName()) == bearer(oldTok) {
			return 401
		}
		return 200
	}}
	if _, err := s.Do(context.Background(), buildReq(t), st.send); err != nil {
		t.Fatal(err)
	}
	if after := capture(t, f); !reflect.DeepEqual(before, after) {
		t.Error("the directory changed during the retry flow")
	}
}

func TestOpenFlagsAreReadOnly(t *testing.T) {
	for name, flag := range map[string]int{
		"O_WRONLY": os.O_WRONLY, "O_RDWR": os.O_RDWR, "O_CREATE": os.O_CREATE,
		"O_TRUNC": os.O_TRUNC, "O_APPEND": os.O_APPEND, "O_EXCL": os.O_EXCL, "O_SYNC": os.O_SYNC,
	} {
		if openFlags&flag != 0 {
			t.Errorf("openFlags includes %s", name)
		}
	}
}

// Only Open opens the store, and nothing opens it at
// construction of the options or at validation.
func TestOnlyOpenOpensTheStore(t *testing.T) {
	f := newFixture(t)
	f.put(storeDoc(fakeToken("o", inFuture(time.Hour)), fakeAccount("o")), 0o600)
	opens := countOpens(t)
	_ = ValidateEnv()
	_ = WithClock(newClock())
	_ = WithLogger(nil)
	if opens.Load() != 0 {
		t.Fatalf("opens = %d before Open", opens.Load())
	}
	if _, err := Open(context.Background()); err != nil {
		t.Fatal(err)
	}
	if opens.Load() != 1 {
		t.Errorf("opens = %d after Open", opens.Load())
	}
}

// A symlink to a private regular file is followed (a dotfile manager's layout);
// the descriptor checks apply to the target.
func TestSymlinkedStoreIsJudgedByItsTarget(t *testing.T) {
	f := newFixture(t)
	target := f.path() + ".real"
	b := []byte(`{}`)
	if err := os.WriteFile(target, b, 0o600); err != nil {
		t.Fatal(err)
	}
	f.put(storeDoc(fakeToken("sl", inFuture(time.Hour)), fakeAccount("sl")), 0o600)
	if err := os.Rename(f.path(), target); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, f.path()); err != nil {
		t.Skip("symlinks unavailable")
	}
	openFixture(t)
	if err := os.Chmod(target, 0o644); err != nil {
		t.Fatal(err)
	}
	var se *StoreError
	if _, err := Open(context.Background(), WithClock(newClock())); !errors.As(err, &se) || se.Reason() != ReasonLooseMode {
		t.Fatalf("got %v", err)
	}
}
