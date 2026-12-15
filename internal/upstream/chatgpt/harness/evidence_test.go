package harness

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestAttestStoreComputesHashAndMtimeInProcess runs against the synthetic store
// only: the hash is compared with an independent computation, the mtime with the
// one the test set, and a change in either is seen.
func TestAttestStoreComputesHashAndMtimeInProcess(t *testing.T) {
	store := pinStore(t, "att")
	when := time.Date(2026, 12, 13, 19, 0, 0, 0, time.UTC)
	if err := os.Chtimes(store.file, when, when); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(store.file)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)

	a, err := AttestStore(store.file)
	if err != nil {
		t.Fatal(err)
	}
	if a.SHA256 != hex.EncodeToString(sum[:]) || !a.MTime.Equal(when) || a.Size != int64(len(raw)) || a.MTime.Location() != time.UTC {
		t.Errorf("attestation %+v", a)
	}

	// the same bytes, a new mtime: the hash holds, the mtime differs
	later := when.Add(time.Minute)
	if err := os.Chtimes(store.file, later, later); err != nil {
		t.Fatal(err)
	}
	b, _ := AttestStore(store.file)
	if b.SHA256 != a.SHA256 || b.MTime.Equal(a.MTime) {
		t.Errorf("mtime change: %+v vs %+v", a, b)
	}
	// new bytes: the hash differs
	store.write(t, store.token, synthUUID("att2"))
	c, _ := AttestStore(store.file)
	if c.SHA256 == a.SHA256 {
		t.Error("a content change was not seen")
	}

	t.Run("errors name no content", func(t *testing.T) {
		for _, p := range []string{filepath.Join(store.dir, "absent"), store.dir} {
			_, err := AttestStore(p)
			if err == nil {
				t.Errorf("%q accepted", p)
				continue
			}
			if contains(err.Error(), store.token) || contains(err.Error(), store.account) {
				t.Error("the error carries a value")
			}
		}
	})
}

func TestEvidenceVerdict(t *testing.T) {
	at := func(sum string, m time.Time) *StoreAttestation { return &StoreAttestation{SHA256: sum, MTime: m} }
	t0 := time.Date(2026, 12, 13, 19, 0, 0, 0, time.UTC)
	cases := []struct {
		name string
		ev   Evidence
		want string
	}{
		{"not recorded", Evidence{}, "not-recorded"},
		{"only before", Evidence{StoreBefore: at("a", t0)}, "not-recorded"},
		{"unchanged", Evidence{StoreBefore: at("a", t0), StoreAfter: at("a", t0)}, "unchanged"},
		{"hash changed, Codex run unknown", Evidence{StoreBefore: at("a", t0), StoreAfter: at("b", t0)}, "inconclusive"},
		{"mtime changed, Codex run unknown", Evidence{StoreBefore: at("a", t0), StoreAfter: at("a", t0.Add(time.Second))}, "inconclusive"},
		{"changed with Codex not run attested", Evidence{StoreBefore: at("a", t0), StoreAfter: at("b", t0), CodexNotRunAttested: true}, "changed"},
	}
	for _, c := range cases {
		if got := c.ev.Verdict(); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

// TestArchiveEvidenceRecordsAuthorizationAndCountsNotPayloads checks the record
// states how the run was authorized, carries the request count and the
// attestation, holds no payload field, and passes the harness's own scans.
func TestArchiveEvidenceRecordsAuthorizationAndCountsNotPayloads(t *testing.T) {
	store := pinStore(t, "evd")
	h := newHarness(t)
	a, err := AttestStore(store.file)
	if err != nil {
		t.Fatal(err)
	}
	rel, err := h.ArchiveEvidence("store_attestation", Evidence{
		Route: "chatgpt", AuthorizedVia: AuthorizedViaOperator, Requests: 7, StoreBefore: &a, StoreAfter: &a,
	})
	if err != nil {
		t.Fatal(err)
	}
	raw := mustRead(t, filepath.Join(h.root, rel))
	var got map[string]any
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, raw)
	}
	if got["authorized_via"] != "operator" || got["requests"] != float64(7) || got["store_verdict"] != "unchanged" || got["route"] != "chatgpt" {
		t.Errorf("record %v", got)
	}
	for k := range got {
		for _, bad := range []string{"body", "payload", "content", "prompt", "response", "header", "account", "email"} {
			if strings.Contains(k, bad) {
				t.Errorf("the record has a payload-shaped field %q", k)
			}
		}
	}
	if !strings.HasSuffix(rel, "_store_attestation.json") {
		t.Errorf("name %q", rel)
	}
}
