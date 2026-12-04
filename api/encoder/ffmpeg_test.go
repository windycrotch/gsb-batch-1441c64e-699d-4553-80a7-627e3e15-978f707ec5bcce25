package encoder

import (
	"errors"
	"testing"
	"time"
)

// TestCancelBeforeRunDoesNotStartProcess verifies a cancel that arrives before
// the encoder starts makes Run return ErrCancelled without spawning ffmpeg.
func TestCancelBeforeRunDoesNotStartProcess(t *testing.T) {
	f := NewFFmpeg()
	f.Cancel()

	if err := f.Run("input.mp4", "output.mp4", "{}"); !errors.Is(err, ErrCancelled) {
		t.Fatalf("expected ErrCancelled, got %v", err)
	}

	select {
	case <-f.Done():
	case <-time.After(time.Second):
		t.Fatal("Done channel was not closed")
	}
}

// TestCancelIsIdempotentAndConcurrentSafe verifies repeated and concurrent
// cancels do not panic, even without a started process.
func TestCancelIsIdempotentAndConcurrentSafe(t *testing.T) {
	f := NewFFmpeg()
	done := make(chan struct{})
	for i := 0; i < 8; i++ {
		go func() {
			f.Cancel()
			done <- struct{}{}
		}()
	}
	for i := 0; i < 8; i++ {
		<-done
	}
	if !f.Cancelled() {
		t.Fatal("expected encoder to be marked cancelled")
	}
	_ = f.Snapshot()
}

// TestProgressDoneClosesWithoutRun verifies a progress reporter waiting on the
// completion channel can always unblock.
func TestProgressDoneClosesWithoutRun(t *testing.T) {
	f := NewFFmpeg()
	f.Cancel()
	_ = f.Run("in", "out", "{}")

	select {
	case <-f.ProgressDone():
	case <-time.After(time.Second):
		t.Fatal("ProgressDone was not closed")
	}
}
