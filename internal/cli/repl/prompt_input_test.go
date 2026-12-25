//go:build !windows

package repl

import (
	"bufio"
	"io"
	"os"
	"testing"
	"time"
)

type promptReady chan struct{}

func (p promptReady) Write(b []byte) (int, error) {
	select {
	case p <- struct{}{}:
	default:
	}
	return len(b), nil
}
func TestRemotePromptJoinsReader(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	src := &promptSource{Reader: r}
	ready := make(promptReady, 1)
	ed := newREPLLineEditor(r, bufio.NewReader(src), ready, nil, nil)
	remote := make(chan string, 1)
	go func() { <-ready; remote <- "/exit" }()
	fallback := time.AfterFunc(3*time.Second, func() { w.Close() })
	defer fallback.Stop()
	raw, remoteInput, err := ed.nextPrompt("> ", src, remote)
	if err != nil || !remoteInput || raw != "/exit" || src.Reader != r {
		t.Fatal(raw, remoteInput, err)
	}
	if _, err := io.WriteString(w, "yes\n"); err != nil {
		t.Fatal(err)
	}
	if line, err := ed.in.ReadString('\n'); err != nil || line != "yes\n" {
		t.Fatal("local confirmation lost", line, err)
	}
}
