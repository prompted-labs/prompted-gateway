package server

import (
	"reflect"
	"sort"
	"testing"
)

// TestReconcileForwardsBothWhenPaired: an intact pair (beta + its body field)
// travels together, untouched.
func TestReconcileForwardsBothWhenPaired(t *testing.T) {
	beta := []string{"context-management-2025-06-27"}
	body := map[string]any{"context_management": map[string]any{"strategy": "x"}, "model": "claude"}

	outBeta, outBody, stripped := reconcile(beta, body)

	if !reflect.DeepEqual(outBeta, beta) {
		t.Errorf("beta = %v, want %v (intact pair kept)", outBeta, beta)
	}
	if _, ok := outBody["context_management"]; !ok {
		t.Error("body field context_management dropped despite intact pair")
	}
	if len(stripped) != 0 {
		t.Errorf("stripped = %v, want none for an intact pair", stripped)
	}
}

// TestReconcileStripsBetaWhenFieldMissing: a beta header without its paired body
// field is stripped (strip-both semantics → feature degrades quietly, no 400).
func TestReconcileStripsBetaWhenFieldMissing(t *testing.T) {
	beta := []string{"context-management-2025-06-27"}
	body := map[string]any{"model": "claude"} // field absent

	outBeta, _, stripped := reconcile(beta, body)

	if len(outBeta) != 0 {
		t.Errorf("beta = %v, want empty (half-pair beta stripped)", outBeta)
	}
	if !reflect.DeepEqual(stripped, []string{"context-management-2025-06-27"}) {
		t.Errorf("stripped = %v, want the stripped beta token", stripped)
	}
}

// TestReconcileStripsFieldWhenBetaMissing: a body field without its paired beta
// header is stripped (strip-both semantics → no half-pair reaches upstream).
func TestReconcileStripsFieldWhenBetaMissing(t *testing.T) {
	beta := []string{} // beta absent
	body := map[string]any{"context_management": map[string]any{"strategy": "x"}, "model": "claude"}

	_, outBody, stripped := reconcile(beta, body)

	if _, ok := outBody["context_management"]; ok {
		t.Error("body field context_management kept despite missing beta half — a half-pair would 400 upstream")
	}
	if !reflect.DeepEqual(stripped, []string{"context_management"}) {
		t.Errorf("stripped = %v, want the stripped body field", stripped)
	}
}

// TestReconcileForwardsUnknownBetaVerbatim: unknown beta tokens (the open list)
// are forwarded verbatim, never allowlisted away.
func TestReconcileForwardsUnknownBetaVerbatim(t *testing.T) {
	beta := []string{"some-future-beta-2027-01-01", "another-unknown-2027-02-02"}
	body := map[string]any{"model": "claude"}

	outBeta, _, stripped := reconcile(beta, body)

	if !reflect.DeepEqual(outBeta, beta) {
		t.Errorf("beta = %v, want %v (unknown tokens forwarded verbatim)", outBeta, beta)
	}
	if len(stripped) != 0 {
		t.Errorf("stripped = %v, want none for unknown open-list tokens", stripped)
	}
}

// TestReconcileHeaderOnlyToggleKept: a header-only beta (no paired body field) is
// always kept — there is no field half to desync from.
func TestReconcileHeaderOnlyToggleKept(t *testing.T) {
	beta := []string{"fine-grained-tool-streaming-2025-05-14"}
	body := map[string]any{"model": "claude"}

	outBeta, _, stripped := reconcile(beta, body)

	if !reflect.DeepEqual(outBeta, beta) {
		t.Errorf("beta = %v, want %v (header-only toggle kept)", outBeta, beta)
	}
	if len(stripped) != 0 {
		t.Errorf("stripped = %v, want none for a header-only toggle", stripped)
	}
}

// TestReconcileMixedIntactAndHalfPair: intact pairs survive while a co-present
// half-pair is collapsed — the atomic guarantee holds per-feature.
func TestReconcileMixedIntactAndHalfPair(t *testing.T) {
	beta := []string{"context-management-2025-06-27", "output-config-2025-06-27"}
	body := map[string]any{
		"context_management": map[string]any{"strategy": "x"}, // intact with its beta
		// output_config absent → its beta is a half-pair
		"model": "claude",
	}

	outBeta, outBody, stripped := reconcile(beta, body)

	if _, ok := outBody["context_management"]; !ok {
		t.Error("intact context_management pair should survive")
	}
	wantBeta := []string{"context-management-2025-06-27"}
	if !reflect.DeepEqual(outBeta, wantBeta) {
		t.Errorf("beta = %v, want %v (half-pair output-config beta stripped)", outBeta, wantBeta)
	}
	sort.Strings(stripped)
	if !reflect.DeepEqual(stripped, []string{"output-config-2025-06-27"}) {
		t.Errorf("stripped = %v, want the half-pair output-config beta", stripped)
	}
}

func TestParseBetaHeader(t *testing.T) {
	got := parseBetaHeader(" a , b ,, c ")
	want := []string{"a", "b", "c"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("parseBetaHeader = %v, want %v", got, want)
	}
	if parseBetaHeader("") != nil {
		t.Error("parseBetaHeader(\"\") should be nil")
	}
}
