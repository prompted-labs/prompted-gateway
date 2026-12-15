//go:build live

package harness

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/prompted-labs/prompted-gateway/internal/gates"
	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/internal/codexstore"
)

// These tests are the live entry points of the harness. They are built only
// with `-tags live`, and each skips unless GATEWAY_LIVE_TESTS is exactly 1.
// They contact no host: they read the Codex login store the way the gateway
// does (read-only, through codexstore) and write evidence to the archive
// directory the live runner uses (test-output). They are run by hand by a
// person who has opted in to the live run, never unattended, and never in CI.

func requireLive(t *testing.T) {
	t.Helper()
	if os.Getenv("GATEWAY_LIVE_TESTS") != "1" {
		t.Skip("live harness tests need GATEWAY_LIVE_TESTS=1")
	}
}

// liveHarness opens the real store, builds a harness over the repository root
// and loads the credential into it.
func liveHarness(t *testing.T) (*Harness, *codexstore.Store) {
	t.Helper()
	root, err := gates.FindRoot(".")
	if err != nil {
		t.Fatal(err)
	}
	st, err := codexstore.Open(context.Background())
	if err != nil {
		t.Fatalf("the login store could not be opened: %v", err)
	}
	h, err := New(Config{Root: root, Scan: func(_ string, data []byte) []string { return gates.ContentScanPatternNames(data) }})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.LoadCredentials(context.Background(), st); err != nil {
		t.Fatalf("loading the credential: %v", err)
	}
	return h, st
}

// TestLiveStoreAttestation records the store's hash, mtime and size around a
// window in which no request is made, and archives the evidence record
// (authorization recorded, zero requests). GATEWAY_LIVE_CODEX_NOT_RUN=1 carries
// the record that the Codex CLI was not run during the window.
func TestLiveStoreAttestation(t *testing.T) {
	requireLive(t)
	h, st := liveHarness(t)
	before, err := AttestStore(st.Path())
	if err != nil {
		t.Fatal(err)
	}
	after, err := AttestStore(st.Path())
	if err != nil {
		t.Fatal(err)
	}
	rel, err := h.ArchiveEvidence("store_attestation", Evidence{
		Route: "chatgpt", AuthorizedVia: AuthorizedViaOperator, Requests: 0,
		StoreBefore: &before, StoreAfter: &after,
		CodexNotRunAttested: os.Getenv("GATEWAY_LIVE_CODEX_NOT_RUN") == "1",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("evidence record: %s", rel)
}

// TestLiveCheckMode cleans and scans files archived by other means. The paths
// are GATEWAY_LIVE_CHECK_PATHS, comma separated, under the repository root.
// GATEWAY_LIVE_CHECK_CLEAN=0 reports without rewriting.
func TestLiveCheckMode(t *testing.T) {
	requireLive(t)
	raw := os.Getenv("GATEWAY_LIVE_CHECK_PATHS")
	if raw == "" {
		t.Skip("no GATEWAY_LIVE_CHECK_PATHS")
	}
	h, _ := liveHarness(t)
	results, err := h.Check(strings.Split(raw, ","), os.Getenv("GATEWAY_LIVE_CHECK_CLEAN") != "0")
	for _, r := range results {
		t.Logf("%s cleaned=%v findings=%v", r.Path, r.Cleaned, r.Findings)
	}
	if err != nil {
		t.Fatal(err)
	}
}
