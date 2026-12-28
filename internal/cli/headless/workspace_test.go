package headless

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	pubconfig "github.com/sparrow-agent/sparrow-agent/config"
	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/run"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
	"github.com/sparrow-agent/sparrow-agent/internal/runtime"
	"github.com/sparrow-agent/sparrow-agent/internal/workspace"
)

type wsFakeProvider struct {
	calls       int
	writeArgs   string
	beforeFinal func()
}

func (p *wsFakeProvider) Name() string { return "fake" }
func (p *wsFakeProvider) Models() []provider.Model {
	return []provider.Model{{Provider: "fake", ID: "fake-model"}}
}
func (p *wsFakeProvider) StreamCompletion(ctx context.Context, req provider.CompletionRequest) (*provider.AssistantMessageEventStream, error) {
	p.calls++
	var msg agentcore.AssistantMessage
	if p.calls == 1 {
		msg = agentcore.AssistantMessage{
			RoleField:  agentcore.RoleAssistant,
			Content:    agentcore.ContentList{agentcore.NewToolCallContent("w1", "write", json.RawMessage(p.writeArgs))},
			StopReason: agentcore.StopReasonToolUse,
		}
	} else {
		if p.beforeFinal != nil {
			p.beforeFinal()
		}
		msg = agentcore.AssistantMessage{
			RoleField:  agentcore.RoleAssistant,
			Content:    agentcore.ContentList{agentcore.NewTextContent("agent finished")},
			StopReason: agentcore.StopReasonEndTurn,
		}
	}
	s := provider.NewAssistantMessageEventStream(0)
	go func() {
		_ = s.Emit(ctx, provider.StreamStartEvent{Partial: msg})
		_ = s.Emit(ctx, provider.StreamDoneEvent{Message: msg})
		s.Close()
	}()
	return s, nil
}

func setupHeadlessWSRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	base := []string{"-c", "user.name=T", "-c", "user.email=t@example.com"}
	for _, args := range [][]string{{"init"}} {
		cmd := exec.Command("git", append(base, args...)...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git init: %v %s", err, out)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("HEAD CONTENT\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("git", append(base, "add", ".")...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git add: %v %s", err, out)
	}
	cmd = exec.Command("git", append(base, "commit", "-m", "init")...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git commit: %v %s", err, out)
	}
	return dir
}

func runHeadlessWS(t *testing.T, repo string, autoApply bool, beforeFinal func()) (int, string) {
	return runHeadlessWSDir(t, repo, autoApply, beforeFinal)
}

func runHeadlessWSDir(t *testing.T, repo string, autoApply bool, beforeFinal func()) (int, string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("SPARROW_HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg"))
	cfg := pubconfig.Config{Workspace: pubconfig.WorkspaceConfig{Mode: "worktree"}}
	env, err := run.SetupEnvWithDisabledPluginsAndConfig("fake-model", "", "", "openai", "k", false, true, "", nil, false, run.ToolPolicy{}, repo, nil, &cfg)
	if err != nil {
		t.Fatalf("SetupEnv: %v", err)
	}
	fp := &wsFakeProvider{writeArgs: `{"path":"a.txt","content":"CANDIDATE CONTENT\n"}`, beforeFinal: beforeFinal}
	env.Provider = fp
	env.ProviderName = "fake"
	var out, errOut bytes.Buffer
	code := Run(context.Background(), RunParams{
		WorkspaceApply: autoApply,
		Mode:           runtime.PrintMode,
		Env:            env,
		Prompt:         "edit file",
		Model:          "fake-model",
		ThinkingLevel:  "off",
	}, &out, &errOut)
	if env.Workspace != nil && env.Workspace.Candidate != nil {
		t.Cleanup(func() { _ = os.RemoveAll(env.Workspace.Candidate.Dir) })
	}
	return code, errOut.String()
}

func TestHeadlessWorktreeDefaultKeepsOriginalAndSavesBundle(t *testing.T) {
	repo := setupHeadlessWSRepo(t)
	code, stderrText := runHeadlessWS(t, repo, false, nil)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0; stderr=%s", code, stderrText)
	}
	assertNoCandidateDirs(t, stderrText)
	if got := readWSFile(t, filepath.Join(repo, "a.txt")); got != "HEAD CONTENT\n" {
		t.Fatalf("original file changed without apply: %q", got)
	}
	if !strings.Contains(stderrText, "unapplied candidate changes saved") {
		t.Fatalf("stderr missing bundle notice: %s", stderrText)
	}
	// Bundle under first temp home path in stderr must load and apply cleanly.
	idx := strings.Index(stderrText, "unapplied candidate changes saved")
	line := stderrText[idx:]
	path := strings.TrimSpace(strings.SplitN(line, ":", 2)[1])
	path = strings.Fields(path)[0]
	ps, err := workspace.LoadPatchBundle(path)
	if err != nil {
		t.Fatalf("load saved bundle %s: %v", path, err)
	}
	if ps.IsEmpty() {
		t.Fatal("saved bundle patch is empty")
	}
}

func TestHeadlessWorktreeAutoApplySucceedsAndConflictRefuses(t *testing.T) {
	repo := setupHeadlessWSRepo(t)
	code, stderrText := runHeadlessWS(t, repo, true, nil)
	if code != 0 {
		t.Fatalf("auto-apply exit = %d stderr=%s", code, stderrText)
	}
	assertNoCandidateDirs(t, stderrText)
	if got := readWSFile(t, filepath.Join(repo, "a.txt")); got != "CANDIDATE CONTENT\n" {
		t.Fatalf("auto-apply did not update original: %q", got)
	}

	// Conflict: external edit to original happens after candidate baseline while
	// agent runs -> auto-apply must refuse, preserve external edit, exit non-zero.
	repo2 := setupHeadlessWSRepo(t)
	external := func() {
		_ = os.WriteFile(filepath.Join(repo2, "a.txt"), []byte("EXTERNAL DURING RUN\n"), 0o644)
	}
	code2, stderr2 := runHeadlessWS(t, repo2, true, external)
	if code2 == 0 {
		t.Fatalf("conflicting auto-apply must exit non-zero, stderr=%s", stderr2)
	}
	if got := readWSFile(t, filepath.Join(repo2, "a.txt")); got != "EXTERNAL DURING RUN\n" {
		t.Fatalf("conflict overwrote external edit: %q", got)
	}
	// Conflict auto-apply must PRESERVE the candidate directory path on disk.
	if !strings.Contains(stderr2, "candidate worktree PRESERVED on disk") {
		t.Fatalf("conflict stderr should report preserved candidate dir: %s", stderr2)
	}
}

func assertNoCandidateDirs(t *testing.T, stderrText string) {
	t.Helper()
	for _, line := range strings.Split(stderrText, "\n") {
		if strings.Contains(line, "candidate worktree PRESERVED") {
			t.Fatalf("unexpected preserved candidate on success path: %s", line)
		}
	}
}

func readWSFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
