//go:build !windows

package repl

import (
	"bufio"
	"bytes"
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/muesli/cancelreader"
	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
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
	ready := make(promptReady, 1)
	ed := newREPLLineEditor(r, bufio.NewReader(src), ready, nil, nil)

	remind := make(chan time.Time, 1)
	go func() {
		<-ready
		_, _ = w.Write([]byte("partial draft"))
		time.Sleep(40 * time.Millisecond)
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
	if ed.draft != "partial draft" {
		t.Fatalf("ed.draft = %q, want %q", ed.draft, "partial draft")
	}
	// Finish the line on stdin; the next prompt must join the preserved draft
	// prefix with the remaining text.
	if _, err := w.Write([]byte(" continued\n")); err != nil {
		t.Fatal(err)
	}
	raw, _, _, err = ed.nextPromptRemind("> ", src, nil, nil)
	if err != nil {
		t.Fatalf("second prompt err: %v", err)
	}
	if got := strings.TrimSpace(raw); got != "partial draft continued" {
		t.Fatalf("merged prompt = %q, want %q", got, "partial draft continued")
	}
}

type cancelAfterReader struct {
	data []byte
	pos  int
}

func (r *cancelAfterReader) Read(p []byte) (int, error) {
	if r.pos < len(r.data) {
		n := copy(p, r.data[r.pos:])
		r.pos += n
		return n, nil
	}
	return 0, cancelreader.ErrCanceled
}

func TestEditLoopCancelClearsRenderedDraft(t *testing.T) {
	// Type "line1", Shift+Enter (CSI-u "\x1b[13;2u"), then "line2", then cancel.
	in := &cancelAfterReader{data: []byte("line1\x1b[13;2uline2")}
	var out bytes.Buffer
	ed := newREPLLineEditor(nil, bufio.NewReader(in), &out, nil, nil)

	got, err := ed.editLoop("> ")
	if err != cancelreader.ErrCanceled {
		t.Fatalf("err = %v, want ErrCanceled", err)
	}
	if got != "line1\nline2" {
		t.Fatalf("draft = %q, want %q", got, "line1\nline2")
	}
	s := out.String()
	// Clearing the 2-line rendered block must move up 1 line and clear to end.
	if !strings.HasSuffix(s, "\033[1A\r\033[J") {
		t.Fatalf("expected editLoop cancel to clear multi-line draft, tail=%q", s[max(0, len(s)-32):])
	}
}

type signalingProvider struct {
	reply  string
	called chan struct{}
	calls  int
}

func (p *signalingProvider) Name() string { return "faux" }
func (p *signalingProvider) Models() []provider.Model {
	return []provider.Model{{Provider: "faux", ID: "faux"}}
}
func (p *signalingProvider) StreamCompletion(ctx context.Context, _ provider.CompletionRequest) (*provider.AssistantMessageEventStream, error) {
	p.calls++
	select {
	case p.called <- struct{}{}:
	default:
	}
	partial := agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant}
	withText := partial
	withText.Content = agentcore.ContentList{agentcore.NewTextContent(p.reply)}
	final := withText
	final.StopReason = agentcore.StopReasonEndTurn
	s := provider.NewAssistantMessageEventStream(0)
	go func() {
		_ = s.Emit(ctx, provider.StreamStartEvent{Partial: partial})
		_ = s.Emit(ctx, provider.StreamTextEvent{Partial: withText})
		_ = s.Emit(ctx, provider.StreamDoneEvent{Message: final})
		s.Close()
	}()
	return s, nil
}

func TestREPLFutureReminderWakesIdle(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	called := make(chan struct{}, 1)
	p := &signalingProvider{reply: "woke up", called: called}
	deps, _ := newTestDeps(t, p)
	sched := agenttool.NewSchedule()
	deps.schedule = sched

	at := time.Now().Add(40 * time.Millisecond).UTC()
	if _, err := sched.Create("wake me", &at, 0); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	done := make(chan error, 1)
	go func() {
		done <- runREPL(r, &out, deps)
	}()

	select {
	case <-called:
	case <-time.After(3 * time.Second):
		_ = w.Close()
		t.Fatal("timed out waiting for idle reminder to wake runREPL")
	}
	_ = w.Close()
	if err := <-done; err != nil {
		t.Fatalf("runREPL: %v", err)
	}
	if p.calls != 1 {
		t.Fatalf("provider calls = %d, want 1", p.calls)
	}
	if !strings.Contains(out.String(), "woke up") {
		t.Fatalf("expected assistant reply in output, got:\n%s", out.String())
	}
}
