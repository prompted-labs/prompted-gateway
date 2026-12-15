package upstream

import (
	"context"
	"errors"
	"io"
	"testing"
)

func TestMarkNotSent(t *testing.T) {
	if MarkNotSent(nil) != nil || IsNotSent(nil) {
		t.Error("nil must stay nil and unmarked")
	}
	typed := NewError(MsgPDFUnsupported)
	m := MarkNotSent(typed)
	if !IsNotSent(m) || typed.NotSent {
		t.Error("a typed error is copied with the flag; the original is untouched")
	}
	if ue, ok := AsError(m); !ok || ue.MessageID() != MsgPDFUnsupported || ue.Msg != typed.Msg || ue.Status != typed.Status {
		t.Errorf("the copy lost its row: %+v", ue)
	}
	plain := MarkNotSent(io.ErrUnexpectedEOF)
	if !IsNotSent(plain) || !errors.Is(plain, io.ErrUnexpectedEOF) || plain.Error() != io.ErrUnexpectedEOF.Error() {
		t.Error("a plain error is wrapped and still matches")
	}
	if again := MarkNotSent(plain); again != plain {
		t.Error("marking twice must not wrap twice")
	}
	if IsNotSent(io.ErrUnexpectedEOF) || IsNotSent(typed) {
		t.Error("an unmarked error reads as not sent")
	}
	if !errors.Is(MarkNotSent(context.Canceled), context.Canceled) {
		t.Error("the marker hides the cancellation")
	}
}

func TestAttemptsSink(t *testing.T) {
	NoteAttempt(context.Background()) // no sink: no effect, no panic
	ctx, a := WithAttempts(context.Background())
	if a.Count() != 0 || len(a.All()) != 0 {
		t.Error("a fresh sink is not empty")
	}
	NoteAttempt(ctx)
	NoteAttempt(ctx)
	all := a.All()
	if a.Count() != 2 || len(all) != 2 || all[1].Start.Before(all[0].Start) {
		t.Errorf("count %d, %v", a.Count(), all)
	}
	var nilSink *Attempts
	if nilSink.Count() != 0 || nilSink.All() != nil {
		t.Error("a nil sink must read as empty")
	}
	// A child sink forwards to its parent; the parent never sees a note twice.
	pctx, parent := WithAttempts(context.Background())
	cctx, child := WithAttempts(pctx)
	NoteAttempt(cctx)
	NoteAttempt(pctx)
	if child.Count() != 1 || parent.Count() != 2 {
		t.Errorf("child %d, parent %d, want 1 and 2", child.Count(), parent.Count())
	}
}
