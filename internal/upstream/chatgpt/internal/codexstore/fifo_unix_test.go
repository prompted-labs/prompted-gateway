//go:build unix

package codexstore

import (
	"context"
	"errors"
	"syscall"
	"testing"
	"time"
)

// A FIFO at the store path must be refused, not block the open.
func TestFIFOAtTheStorePathIsRefusedWithoutBlocking(t *testing.T) {
	f := newFixture(t)
	if err := syscall.Mkfifo(f.path(), 0o600); err != nil {
		t.Skip("mkfifo unavailable")
	}
	done := make(chan error, 1)
	go func() {
		_, err := Open(context.Background(), WithClock(newClock()))
		done <- err
	}()
	select {
	case err := <-done:
		var se *StoreError
		if !errors.As(err, &se) || se.Reason() != ReasonNotRegular {
			t.Fatalf("got %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("Open blocked on a FIFO")
	}
}
