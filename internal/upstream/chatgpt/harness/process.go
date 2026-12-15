package harness

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"sync"
)

// stderrCap bounds the stderr one process may leave in memory.
const stderrCap = 16 << 20

// stderrSlug is the archive slug of a captured gateway stderr.
const stderrSlug = "gateway_stderr"

// ProcessSpec describes a process the harness starts.
type ProcessSpec struct {
	// Path is the executable.
	Path string
	// Args are its arguments.
	Args []string
	// Dir is its working directory (empty: the harness's).
	Dir string
	// Env is the child's whole environment. The child inherits nothing else, so
	// a variable in this process (a key, a store location) never reaches it by
	// accident.
	Env []string
}

// capBuffer is a bounded, concurrency-safe io.Writer. It always reports the
// full write, so the child never sees a short write, and counts what it drops.
type capBuffer struct {
	mu      sync.Mutex
	limit   int
	buf     bytes.Buffer
	dropped int64
}

func (c *capBuffer) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	room := c.limit - c.buf.Len()
	if room > len(p) {
		room = len(p)
	}
	if room > 0 {
		c.buf.Write(p[:room])
	}
	c.dropped += int64(len(p) - max(room, 0))
	return len(p), nil
}

func (c *capBuffer) snapshot() ([]byte, int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]byte(nil), c.buf.Bytes()...), c.dropped
}

// Process is a process the harness started and whose stderr it holds. The
// stderr is never exposed: the only way out of the harness is ArchiveStderr,
// which redacts and scans it.
type Process struct {
	h      *Harness
	cmd    *exec.Cmd
	stderr *capBuffer
	done   chan struct{}
	err    error
}

// StartProcess starts spec's process with its stderr captured. Standard input
// and output go nowhere. ctx cancellation kills the process.
func (h *Harness) StartProcess(ctx context.Context, spec ProcessSpec) (*Process, error) {
	return h.startProcess(ctx, spec, stderrCap)
}

func (h *Harness) startProcess(ctx context.Context, spec ProcessSpec, limit int) (*Process, error) {
	if spec.Path == "" {
		return nil, errors.New("harness: ProcessSpec.Path is required")
	}
	cmd := exec.CommandContext(ctx, spec.Path, spec.Args...)
	cmd.Dir = spec.Dir
	cmd.Env = append([]string{}, spec.Env...)
	p := &Process{h: h, cmd: cmd, stderr: &capBuffer{limit: limit}, done: make(chan struct{})}
	cmd.Stderr = p.stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("harness: starting the process failed: %w", err)
	}
	go func() {
		p.err = cmd.Wait()
		close(p.done)
	}()
	return p, nil
}

// Wait blocks until the process has exited and returns its exit code (-1 when a
// signal ended it). A non-zero exit is not an error here: it is the code.
func (p *Process) Wait() (int, error) {
	<-p.done
	var ee *exec.ExitError
	if p.err != nil && !errors.As(p.err, &ee) {
		return -1, p.err
	}
	return p.cmd.ProcessState.ExitCode(), nil
}

// Stop asks the process to end with an interrupt and waits for it. If ctx ends
// first, the process is killed and Stop still waits for it to be gone.
func (p *Process) Stop(ctx context.Context) error {
	select {
	case <-p.done:
		return nil
	default:
	}
	_ = p.cmd.Process.Signal(os.Interrupt)
	select {
	case <-p.done:
	case <-ctx.Done():
		_ = p.cmd.Process.Kill()
		<-p.done
	}
	return nil
}

// ArchiveStderr writes the captured stderr through the harness's writer (a
// .log under <thing>/<date>/ in the archive directory, slug gateway_stderr):
// redaction, the verbatim scan, the content scan, then keep or remove. It needs
// the process to have exited. A truncated capture says so in a final line.
func (p *Process) ArchiveStderr() (string, error) {
	select {
	case <-p.done:
	default:
		return "", errors.New("harness: the process is still running")
	}
	b, dropped := p.stderr.snapshot()
	if dropped > 0 {
		b = append(b, []byte("\n[harness: stderr truncated; "+strconv.FormatInt(dropped, 10)+" bytes dropped]\n")...)
	}
	return p.h.Archive(stderrSlug, "log", b)
}
