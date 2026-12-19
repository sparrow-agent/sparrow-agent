package repl

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
)

func TestREPLShellCommandContextInjection(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("bash not available on windows")
	}
	p := &replProvider{reply: "ok"}
	deps, store := newTestDeps(t, p)
	deps.cwd = t.TempDir()

	var out bytes.Buffer
	if err := runREPL(strings.NewReader("!echo hello-repl\n"), &out, deps); err != nil {
		t.Fatalf("runREPL: %v", err)
	}
	if p.calls != 0 {
		t.Errorf("shell command must not invoke provider, got %d calls", p.calls)
	}
	if !strings.Contains(out.String(), "hello-repl") {
		t.Errorf("stdout missing shell output: %q", out.String())
	}
	if len(deps.agentCtx.Messages) != 1 {
		t.Fatalf("len(Messages) = %d, want 1", len(deps.agentCtx.Messages))
	}
	txt := agentcore.ContentToText(deps.agentCtx.Messages[0].(agentcore.UserMessage).Content)
	if !strings.Contains(txt, "<bash-input>\necho hello-repl\n</bash-input>") || !strings.Contains(txt, "hello-repl") {
		t.Errorf("injected message = %q", txt)
	}
	_, persistedMsgs, _, _, err := store.LoadActiveBranchWithIDs(deps.header.ID, "")
	if err != nil {
		t.Fatalf("LoadActiveBranchWithIDs: %v", err)
	}
	if len(persistedMsgs) != 1 {
		t.Errorf("persisted len = %d, want 1", len(persistedMsgs))
	}
}

func TestREPLDoubleBangExcludesFromContext(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("bash not available on windows")
	}
	p := &replProvider{reply: "ok"}
	deps, _ := newTestDeps(t, p)
	deps.cwd = t.TempDir()

	var out bytes.Buffer
	if err := runREPL(strings.NewReader("!!echo local-only\n"), &out, deps); err != nil {
		t.Fatalf("runREPL: %v", err)
	}
	if p.calls != 0 {
		t.Errorf("!! must not invoke provider, got %d calls", p.calls)
	}
	if !strings.Contains(out.String(), "local-only") {
		t.Errorf("stdout missing shell output: %q", out.String())
	}
	if len(deps.agentCtx.Messages) != 0 {
		t.Errorf("!! must not inject into context, got %d messages", len(deps.agentCtx.Messages))
	}
}

func TestREPLBareBangAndNonZeroExit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("bash not available on windows")
	}
	p := &replProvider{reply: "ok"}
	deps, _ := newTestDeps(t, p)
	deps.cwd = t.TempDir()

	var out bytes.Buffer
	if err := runREPL(strings.NewReader("!\n!exit 4\n"), &out, deps); err != nil {
		t.Fatalf("runREPL: %v", err)
	}
	if p.calls != 0 {
		t.Errorf("must not invoke provider, got %d calls", p.calls)
	}
	got := out.String()
	if !strings.Contains(got, "usage: !<command>") {
		t.Errorf("missing usage hint: %q", got)
	}
	if !strings.Contains(got, "[exit code 4]") {
		t.Errorf("missing exit code status: %q", got)
	}
	if len(deps.agentCtx.Messages) != 1 {
		t.Fatalf("expected 1 context message from !exit 4, got %d", len(deps.agentCtx.Messages))
	}
}

func TestREPLAtFileMentionResolution(t *testing.T) {
	p := &replProvider{reply: "done"}
	deps, _ := newTestDeps(t, p)
	deps.cwd = t.TempDir()
	if err := os.WriteFile(filepath.Join(deps.cwd, "note.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if err := runREPL(strings.NewReader("check @note.txt\n"), &out, deps); err != nil {
		t.Fatalf("runREPL: %v", err)
	}
	if p.calls != 1 {
		t.Fatalf("calls = %d, want 1", p.calls)
	}
	if len(deps.agentCtx.Messages) < 1 {
		t.Fatalf("expected user message in context")
	}
	userMsg := deps.agentCtx.Messages[0].(agentcore.UserMessage)
	txt := agentcore.ContentToText(userMsg.Content)
	if !strings.Contains(txt, "<referenced-files>") || !strings.Contains(txt, "- file: note.txt") {
		t.Errorf("expected <referenced-files> hint in user message: %q", txt)
	}
}
