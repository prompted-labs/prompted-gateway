package harness

import (
	"context"
	"errors"
	"os"
	"os/signal"
	"strings"
	"testing"

	"github.com/prompted-labs/prompted-gateway/internal/gates"
)

// The child of these tests is the test binary itself, run for one test
// (TestHelperProcess). It is told what to do through its explicit environment.

const (
	helperMode  = "PGW_HARNESS_HELPER"
	helperText  = "PGW_HARNESS_TEXT"
	helperExit  = "PGW_HARNESS_EXIT"
	helperProbe = "PGW_HARNESS_PROBE"
)

// TestHelperProcess is not a test: it is the child process of the capture tests.
func TestHelperProcess(t *testing.T) {
	switch os.Getenv(helperMode) {
	case "":
		t.Skip("helper process only")
	case "print":
		os.Stderr.WriteString(os.Getenv(helperText))
		if os.Getenv(helperProbe) == "" {
			os.Stderr.WriteString("\nprobe: environment does not carry the parent's variable\n")
		} else {
			os.Stderr.WriteString("\nprobe: LEAKED parent variable\n")
		}
		if os.Getenv(helperExit) != "" {
			os.Exit(3)
		}
		os.Exit(0)
	case "block":
		c := make(chan os.Signal, 1)
		signal.Notify(c, os.Interrupt)
		<-c
		os.Exit(0)
	case "ignore":
		c := make(chan os.Signal, 1)
		signal.Notify(c, os.Interrupt)
		for range c {
		}
	}
}

func (h *Harness) startHelper(t *testing.T, mode, text string, extra ...string) *Process {
	t.Helper()
	return h.startHelperLimit(t, stderrCap, mode, text, extra...)
}

func (h *Harness) startHelperLimit(t *testing.T, limit int, mode, text string, extra ...string) *Process {
	t.Helper()
	env := append([]string{helperMode + "=" + mode, helperText + "=" + text}, extra...)
	p, err := h.startProcess(context.Background(), ProcessSpec{
		Path: os.Args[0], Args: []string{"-test.run=^TestHelperProcess$"}, Env: env,
	}, limit)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestStderrCaptureIsArchivedThroughTheRedactor(t *testing.T) {
	store := pinStore(t, "proc")
	h := newHarness(t)
	jwtShape := gates.Join("ey", "Jh", "bGciOiJIUzI1NiJ9") + "." + opaqueVal("pj", 30) + "." + opaqueVal("ps", 30)
	home := h.homes[0]
	t.Setenv(helperProbe, "set-in-the-parent")

	p := h.startHelper(t, "print", "gateway line at "+home+"/repo with "+jwtShape)
	code, err := p.Wait()
	if err != nil || code != 0 {
		t.Fatalf("exit %d err %v", code, err)
	}
	rel, err := p.ArchiveStderr()
	if err != nil {
		t.Fatal(err)
	}
	if rel != "test-output/live/2026-12-13/204107Z_gateway_stderr.log" {
		t.Errorf("path %q", rel)
	}
	body := mustRead(t, h.root+"/"+rel)
	if contains(body, home) || contains(body, jwtShape) || !contains(body, "~/repo") || !contains(body, redactedText) {
		t.Errorf("archived stderr %q", body)
	}
	if !contains(body, "does not carry the parent's variable") {
		t.Errorf("the child inherited the parent's environment: %q", body)
	}
	_ = store
}

func TestStderrWithAVerbatimSecretIsRefusedAndRemoved(t *testing.T) {
	pinStore(t, "procl")
	h := newHarness(t)
	secretVal := "zq" + opaqueVal("ls", 30)
	h.AddSecret("", secretVal)
	p := h.startHelper(t, "print", "boom "+secretVal)
	if _, err := p.Wait(); err != nil {
		t.Fatal(err)
	}
	_, err := p.ArchiveStderr()
	var le *LeakError
	if !errors.As(err, &le) || !le.Removed || contains(err.Error(), secretVal) {
		t.Fatalf("err %v", err)
	}
	if got := dirNames(t, archiveDir(h)); len(got) != 0 {
		t.Errorf("the capture remains: %v", got)
	}
}

func TestExitCodeAndStop(t *testing.T) {
	pinStore(t, "procs")
	h := newHarness(t)

	p := h.startHelper(t, "print", "x", helperExit+"=1")
	if code, err := p.Wait(); err != nil || code != 3 {
		t.Errorf("exit %d err %v", code, err)
	}

	blocked := h.startHelper(t, "block", "")
	if _, err := blocked.ArchiveStderr(); err == nil {
		t.Error("archived the stderr of a running process")
	}
	if err := blocked.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := blocked.Wait(); err != nil {
		t.Errorf("wait after stop: %v", err)
	}
	// a second Stop on an exited process is a no-op
	if err := blocked.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}

	// an already-cancelled context kills a process that ignores the interrupt
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	b2 := h.startHelper(t, "ignore", "")
	if err := b2.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	if code, err := b2.Wait(); err != nil || code == 0 {
		t.Errorf("a killed process: exit %d err %v", code, err)
	}
}

func TestStartProcessRefusals(t *testing.T) {
	pinStore(t, "procr")
	h := newHarness(t)
	if _, err := h.StartProcess(context.Background(), ProcessSpec{}); err == nil {
		t.Error("an empty spec was accepted")
	}
	if _, err := h.StartProcess(context.Background(), ProcessSpec{Path: "/nonexistent/pgw-harness-test"}); err == nil {
		t.Error("a missing executable was accepted")
	}
}

func TestCapBuffer(t *testing.T) {
	c := &capBuffer{limit: 10}
	for _, chunk := range []string{"abcd", "efgh", "ijklmn", "opq"} {
		if n, err := c.Write([]byte(chunk)); n != len(chunk) || err != nil {
			t.Fatalf("Write(%q) = %d, %v", chunk, n, err)
		}
	}
	b, dropped := c.snapshot()
	if string(b) != "abcdefghij" || dropped != 7 {
		t.Errorf("kept %q dropped %d", b, dropped)
	}
}

func TestTruncatedStderrSaysSo(t *testing.T) {
	pinStore(t, "proct")
	h := newHarness(t)
	p := h.startHelperLimit(t, 16, "print", strings.Repeat("a", 64))
	if _, err := p.Wait(); err != nil {
		t.Fatal(err)
	}
	rel, err := p.ArchiveStderr()
	if err != nil {
		t.Fatal(err)
	}
	if body := mustRead(t, h.root+"/"+rel); !contains(body, "[harness: stderr truncated;") {
		t.Errorf("no truncation line: %q", body)
	}
}
