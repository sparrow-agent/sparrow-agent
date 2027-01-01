package repl

import (
	"bufio"
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
)

// TestNextPromptRemindNonCancellableNoGoroutineLeak verifies that on
// non-interruptible readers (pipes/scripts) an un-fired remind timer never
// abandons a background ReadLine goroutine, and an already-fired remind tick is
// delivered via the pre-check without reading from source (#300).
func TestNextPromptRemindNonCancellableNoGoroutineLeak(t *testing.T) {
	in := strings.NewReader("hello\nworld\n")
	src := &promptSource{Reader: in}
	ed := newREPLLineEditor(in, bufio.NewReader(src), &bytes.Buffer{}, nil, nil)

	remind := make(chan time.Time) // open, not firing
	raw, fromRemote, fired, err := ed.nextPromptRemind("> ", src, nil, remind)
	if err != nil || fired || fromRemote || raw != "hello\n" {
		t.Fatalf("got raw=%q remote=%v fired=%v err=%v, want hello line", raw, fromRemote, fired, err)
	}

	// Already-fired remind channel is caught by pre-check without reading.
	firedCh := make(chan time.Time, 1)
	firedCh <- time.Now()
	raw, _, fired, err = ed.nextPromptRemind("> ", src, nil, firedCh)
	if err != nil || !fired || raw != "" {
		t.Fatalf("pre-check fire: raw=%q fired=%v err=%v, want fired=true", raw, fired, err)
	}
	// Remaining input is still intact and read by the very next call (no
	// leftover background reader consumed it).
	raw, _, fired, err = ed.nextPromptRemind("> ", src, nil, nil)
	if err != nil || fired || raw != "world\n" {
		t.Fatalf("remaining input consumed or lost after fire: raw=%q fired=%v err=%v", raw, fired, err)
	}
}

// TestNextPromptRemindRegularFileFallback ensures redirected regular files do
// not abort the REPL even when a remind channel is supplied.
func TestNextPromptRemindRegularFileFallback(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "stdin-*.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString("scripted line\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Seek(0, 0); err != nil {
		t.Fatal(err)
	}

	src := &promptSource{Reader: f}
	ed := newREPLLineEditor(f, bufio.NewReader(src), &bytes.Buffer{}, nil, nil)
	remind := make(chan time.Time)
	raw, fromRemote, fired, err := ed.nextPromptRemind("> ", src, nil, remind)
	if err != nil || fromRemote || fired || raw != "scripted line\n" {
		t.Fatalf("regular file fallback got raw=%q remote=%v fired=%v err=%v", raw, fromRemote, fired, err)
	}
}

// TestREPLIdleDueReminderRunsAsUserTurn verifies that a reminder already due
// when the session reaches the prompt is claimed and executed as a normal
// local user prompt (running streamRun + faux provider) even though user input
// is an immediate EOF (#300).
func TestREPLIdleDueReminderRunsAsUserTurn(t *testing.T) {
	p := &replProvider{reply: "scheduled run done"}
	deps, _ := newTestDeps(t, p)
	sched := agenttool.NewSchedule()
	deps.schedule = sched
	past := time.Now().Add(-time.Second).UTC()
	if _, err := sched.Create("poll ci result", &past, 0); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if err := runREPL(strings.NewReader(""), &out, deps); err != nil {
		t.Fatalf("runREPL: %v", err)
	}
	if p.calls != 1 {
		t.Fatalf("provider calls = %d, want 1 (reminder turn executed)", p.calls)
	}
	found := false
	for _, m := range deps.agentCtx.Messages {
		if u, ok := m.(agentcore.UserMessage); ok && agentcore.ContentToText(u.Content) == "poll ci result" {
			found = true
		}
	}
	if !found {
		t.Fatalf("reminder prompt not found in user messages: %+v", deps.agentCtx.Messages)
	}
	if !strings.Contains(out.String(), "scheduled run done") {
		t.Fatalf("expected assistant reply in output, got:\n%s", out.String())
	}
	// Reminder was claimed once and is not delivered again.
	if got := sched.ClaimDue(time.Now()); got != nil {
		t.Fatalf("reminder not marked delivered: %v", got)
	}
}

func TestREPLReminderEchoNotAddedToHistory(t *testing.T) {
	p := &replProvider{reply: "ok"}
	deps, _ := newTestDeps(t, p)
	sched := agenttool.NewSchedule()
	deps.schedule = sched
	var captured *replLineEditor
	deps.onEditor = func(ed *replLineEditor) { captured = ed }
	past := time.Now().Add(-time.Second).UTC()
	if _, err := sched.Create("poll ci status", &past, 0); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if err := runREPL(strings.NewReader(""), &out, deps); err != nil {
		t.Fatalf("runREPL: %v", err)
	}
	// Reminder prompt must be echoed to the terminal like a visible user turn.
	if !strings.Contains(out.String(), "poll ci status") {
		t.Fatalf("expected reminder prompt echoed to output, got:\n%s", out.String())
	}
	if captured == nil {
		t.Fatal("expected editor captured")
	}
	if len(captured.history) != 0 {
		t.Fatalf("reminder must not enter editor history, got %v", captured.history)
	}
}

func TestREPLReminderSlashAndShellTextSentAsPrompt(t *testing.T) {
	p := &replProvider{reply: "handled as chat"}
	deps, _ := newTestDeps(t, p)
	sched := agenttool.NewSchedule()
	deps.schedule = sched
	past := time.Now().Add(-time.Second).UTC()
	// A reminder whose text looks like a control slash command must NOT clear
	// or exit the REPL; it must reach the model as a normal user prompt.
	if _, err := sched.Create("/exit", &past, 0); err != nil {
		t.Fatal(err)
	}
	pastShell := time.Now().Add(-2 * time.Second).UTC()
	if _, err := sched.Create("!echo pwned", &pastShell, 0); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	// User input is EOF (empty reader); reminders alone should drive two model
	// turns, then the loop continues to EOF and exits cleanly.
	if err := runREPL(strings.NewReader(""), &out, deps); err != nil {
		t.Fatalf("runREPL: %v", err)
	}
	if p.calls != 2 {
		t.Fatalf("provider calls = %d, want 2 (both reminders ran as chat prompts)", p.calls)
	}
	var userTexts []string
	for _, m := range deps.agentCtx.Messages {
		if u, ok := m.(agentcore.UserMessage); ok {
			userTexts = append(userTexts, agentcore.ContentToText(u.Content))
		}
	}
	joined := strings.Join(userTexts, "|")
	if !strings.Contains(joined, "/exit") || !strings.Contains(joined, "!echo pwned") {
		t.Fatalf("expected literal reminder texts in user messages, got %v", userTexts)
	}
}

func TestREPLReminderSkipsFileRefAndReadRootExpansion(t *testing.T) {
	workspace := t.TempDir()
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("top-secret"), 0o600); err != nil {
		t.Fatal(err)
	}

	reg := agenttool.NewToolRegistry()
	if err := reg.Register(&agenttool.ReadTool{Root: workspace}); err != nil {
		t.Fatal(err)
	}

	p := &replProvider{reply: "ok"}
	deps, _ := newTestDeps(t, p)
	deps.cwd = workspace
	deps.reg = reg
	sched := agenttool.NewSchedule()
	deps.schedule = sched
	prompt := "inspect @" + outsideFile
	past := time.Now().Add(-time.Second).UTC()
	if _, err := sched.Create(prompt, &past, 0); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if err := runREPL(strings.NewReader(""), &out, deps); err != nil {
		t.Fatalf("runREPL: %v", err)
	}
	if roots := agenttool.CollectAllowedReadRoots(reg.List()); len(roots) != 0 {
		t.Fatalf("REPL reminder must not expand AllowReadRoots, got %v", roots)
	}
	if len(deps.agentCtx.Messages) == 0 {
		t.Fatal("expected reminder user message")
	}
	user, ok := deps.agentCtx.Messages[0].(agentcore.UserMessage)
	if !ok {
		t.Fatalf("expected UserMessage, got %T", deps.agentCtx.Messages[0])
	}
	if got := agentcore.ContentToText(user.Content); got != prompt {
		t.Fatalf("REPL reminder text rewritten:\ngot:  %q\nwant: %q", got, prompt)
	}
}

func TestREPLRunEnablesIdleWakeup(t *testing.T) {
	t.Setenv("SPARROW_HOME", t.TempDir())
	origIn, origOut := os.Stdin, os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	devNull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		_ = r.Close()
		t.Fatal(err)
	}
	os.Stdin = r
	os.Stdout = devNull
	defer func() {
		os.Stdin = origIn
		os.Stdout = origOut
		_ = r.Close()
		_ = devNull.Close()
	}()

	sched := agenttool.NewSchedule()
	if sched.IdleWakeup() {
		t.Fatal("default Schedule.IdleWakeup() = true, want false")
	}
	if err := Run(Options{
		Model:        "test-model",
		ProviderName: "test",
		Tools:        agenttool.ScheduleTools(sched),
	}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !sched.IdleWakeup() {
		t.Fatal("expected REPL Run to enable IdleWakeup on schedule")
	}
}
