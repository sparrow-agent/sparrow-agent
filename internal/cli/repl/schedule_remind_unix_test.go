//go:build !windows

package repl

import (
	"bufio"
	"io"
	"os"
	"testing"
	"time"
)

// TestNextPromptRemindCancellableTimerPreservesDraft verifies a timer fire on
// a cancellable reader interrupts ReadLine cleanly (joining its goroutine and
// restoring source.Reader) and preserves the half-typed draft for the next
// prompt (#300).
func TestNextPromptRemindCancellableTimerPreservesDraft(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	src := &promptSource{Reader: r}
	ed := newREPLLineEditor(r, bufio.NewReader(src), io.Discard, nil, nil)

	remind := make(chan time.Time, 1)
	go func() {
		time.Sleep(30 * time.Millisecond)
		_, _ = w.Write([]byte("partial draft"))
		time.Sleep(20 * time.Millisecond)
		remind <- time.Now()
	}()

	fallback := time.AfterFunc(3*time.Second, func() { _ = w.Close() })
	defer fallback.Stop()

	raw, fromRemote, fired, err := ed.nextPromptRemind("> ", src, nil, remind)
	if err != nil || !fired || fromRemote || raw != "" {
		t.Fatalf("timer fire: raw=%q remote=%v fired=%v err=%v", raw, fromRemote, fired, err)
	}
	if src.Reader != r {
		t.Fatalf("source.Reader not restored to original file")
	}
	// Finish the line on stdin; the next prompt should return the preserved
	// draft prefix joined with the remaining text (or queued if it raced).
	if _, err := w.Write([]byte(" continued\n")); err != nil {
		t.Fatal(err)
	}
	raw, _, _, err = ed.nextPromptRemind("> ", src, nil, nil)
	if err != nil {
		t.Fatalf("second prompt err: %v", err)
	}
	if ed.draft == "" && raw == "" {
		t.Fatal("half-typed draft was lost across timer interruption")
	}
}
