package tracer_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"testing"
)

// wantCaseBodiesDigest is the SHA-256 of the request bodies of the 14
// requests of T-1 to T-11 in run order, each preceded by its length. It does not
// include ping body B, so it pins that adding B changed no case body by a single
// byte.
const wantCaseBodiesDigest = "fe4d99d73fdba6d742692a276999b7faeef78b69319f8c2f8bc6903e1f9458c9"

func caseBodiesDigest(t *testing.T) (string, int) {
	t.Helper()
	r := newRig(t, true, scripted)
	if _, err := r.runner.RunAll(context.Background()); err != nil {
		t.Fatalf("RunAll: %v", err)
	}
	reqs := r.rec.requests()
	h := sha256.New()
	for _, q := range reqs {
		h.Write([]byte{byte(len(q.body) >> 24), byte(len(q.body) >> 16), byte(len(q.body) >> 8), byte(len(q.body))})
		h.Write(q.body)
	}
	return hex.EncodeToString(h.Sum(nil)), len(reqs)
}

func TestCaseBodiesAreUnchanged(t *testing.T) {
	got, n := caseBodiesDigest(t)
	if n != 14 {
		t.Fatalf("RunAll sent %d requests, want the 14 planned", n)
	}
	if got != wantCaseBodiesDigest {
		t.Errorf("the request bodies of T-1 to T-11 changed: digest %s", got)
	}
}
