package headless

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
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
)

type reviewFakeProvider struct {
	calls   int
	onWrite func(call int)
}

func (p *reviewFakeProvider) Name() string { return "fake" }
func (p *reviewFakeProvider) Models() []provider.Model {
	return []provider.Model{{Provider: "fake", ID: "fake-model"}}
}
func (p *reviewFakeProvider) StreamCompletion(ctx context.Context, req provider.CompletionRequest) (*provider.AssistantMessageEventStream, error) {
	p.calls++
	if p.onWrite != nil {
		p.onWrite(p.calls)
	}
	msg := agentcore.AssistantMessage{
		RoleField:  agentcore.RoleAssistant,
		Content:    agentcore.ContentList{agentcore.NewTextContent("claim done")},
		StopReason: agentcore.StopReasonEndTurn,
	}
	s := provider.NewAssistantMessageEventStream(0)
	go func() {
		_ = s.Emit(ctx, provider.StreamStartEvent{Partial: msg})
		_ = s.Emit(ctx, provider.StreamDoneEvent{Message: msg})
		s.SetResult(msg)
		s.Close()
	}()
	return s, nil
}

func setupReviewRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if r, err := filepath.EvalSymlinks(dir); err == nil {
		dir = r
	}
	files := map[string]string{
		"go.mod":  "module example.com/reviewhl\n\ngo 1.24\n",
		"calc.go": "package reviewhl\nfunc Double(x int) int { return x * 2 }\n",
		"calc_test.go": `package reviewhl
import "testing"
func TestDouble(t *testing.T) { if Double(4) != 8 { t.Fatal("bad double") } }
`,
	}
	for k, v := range files {
		if err := os.WriteFile(filepath.Join(dir, k), []byte(v), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("git", "init", "-b", "main")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	for _, args := range [][]string{
		{"config", "user.name", "T"},
		{"config", "user.email", "t@example.com"},
		{"add", "."},
		{"commit", "-m", "init"},
	} {
		c := exec.Command("git", args...)
		c.Dir = dir
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	return dir
}

func runHeadlessReview(t *testing.T, repo string, level string, approve bool, mode runtime.HeadlessMode, onWrite func(int)) (int, string, string, int) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("SPARROW_HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg"))
	enabled := true
	cfg := pubconfig.Config{Review: pubconfig.ReviewConfig{Enabled: &enabled, Level: level}}
	env, err := run.SetupEnvWithDisabledPluginsAndConfig("fake-model", "", "", "openai", "k", true, true, "", nil, false, run.ToolPolicy{}, repo, nil, &cfg)
	if err != nil {
		t.Fatalf("SetupEnv: %v", err)
	}
	fp := &reviewFakeProvider{onWrite: onWrite}
	env.Provider = fp
	env.ProviderName = "fake"
	var out, errOut bytes.Buffer
	code := Run(context.Background(), RunParams{
		Mode:          mode,
		Env:           env,
		Prompt:        "implement double",
		Model:         "fake-model",
		ThinkingLevel: "off",
		Review:        pubconfig.ReviewConfig{Enabled: &enabled, Level: level},
		Approve:       approve,
	}, &out, &errOut)
	return code, out.String(), errOut.String(), fp.calls
}

func TestHeadlessReviewGateBouncesThenPassesExit0(t *testing.T) {
	repo := setupReviewRepo(t)
	bad := "package reviewhl\nfunc Double(x int) int { return x }\n"
	good := "package reviewhl\nfunc Double(x int) int { return 2 * x }\n"
	code, _, stderrText, calls := runHeadlessReview(t, repo, "standard", true, runtime.PrintMode, func(call int) {
		content := bad
		if call >= 2 {
			content = good
		}
		_ = os.WriteFile(filepath.Join(repo, "calc.go"), []byte(content), 0o644)
	})
	if code != 0 {
		t.Fatalf("expected exit 0 after fix passes review, got %d stderr=%s", code, stderrText)
	}
	if calls != 2 {
		t.Fatalf("expected 2 model calls (initial + 1 gate bounce), got %d", calls)
	}
	if !strings.Contains(stderrText, "✓ Verified:") {
		t.Fatalf("expected verified summary on stderr, got %s", stderrText)
	}
}

func TestHeadlessReviewGateFalseCompletionBoundedExitNonZeroCleanStreamJSON(t *testing.T) {
	repo := setupReviewRepo(t)
	bad := "package reviewhl\nfunc Double(x int) int { return x }\n"
	// Agent keeps claiming done with broken code: gate bounces exactly 2 times
	// (calls = 1 initial + 2 bounces = 3), then stops and returns exit code 1.
	code, outText, stderrText, calls := runHeadlessReview(t, repo, "standard", true, runtime.StreamJSONMode, func(call int) {
		// Write distinct broken content each turn so each failed "fix" is a new
		// candidate snapshot rather than an unchanged digest.
		content := strings.Replace(bad, "func Double", fmt.Sprintf("// revision %d\nfunc Double", call), 1)
		_ = os.WriteFile(filepath.Join(repo, "calc.go"), []byte(content), 0o644)
	})
	if code != 1 {
		t.Fatalf("expected exit 1 for unresolved verification failure, got %d stderr=%s", code, stderrText)
	}
	if calls != 3 {
		t.Fatalf("expected exactly 3 model calls (1 initial + 2 gate retries), got %d", calls)
	}
	if !strings.Contains(stderrText, "unresolved after 2 retries") {
		t.Fatalf("expected unresolved summary on stderr, got %s", stderrText)
	}
	for _, line := range strings.Split(strings.TrimSpace(outText), "\n") {
		if line == "" {
			continue
		}
		if !json.Valid([]byte(line)) {
			t.Fatalf("stdout stream-json polluted by non-JSON line: %q", line)
		}
	}
}

func TestHeadlessReviewGateUntrustedSkipsAndExits0(t *testing.T) {
	repo := setupReviewRepo(t)
	bad := "package reviewhl\nfunc Double(x int) int { return x }\n"
	code, _, stderrText, calls := runHeadlessReview(t, repo, "standard", false, runtime.PrintMode, func(int) {
		_ = os.WriteFile(filepath.Join(repo, "calc.go"), []byte(bad), 0o644)
	})
	if code != 0 {
		t.Fatalf("untrusted skip must not change exit code, got %d stderr=%s", code, stderrText)
	}
	if calls != 1 {
		t.Fatalf("untrusted skip must not bounce model, calls=%d", calls)
	}
	if !strings.Contains(stderrText, "not trusted") || !strings.Contains(stderrText, "skipped") {
		t.Fatalf("expected explicit untrusted skip report on stderr, got %s", stderrText)
	}
}

func TestHeadlessReviewReadOnlyRunNoSummary(t *testing.T) {
	repo := setupReviewRepo(t)
	code, _, stderrText, calls := runHeadlessReview(t, repo, "standard", true, runtime.PrintMode, nil)
	if code != 0 || calls != 1 {
		t.Fatalf("read-only review run code=%d calls=%d stderr=%s", code, calls, stderrText)
	}
	if strings.Contains(stderrText, "Delivery") || strings.Contains(stderrText, "Verified") {
		t.Fatalf("read-only run should not print gate summary, got %s", stderrText)
	}
}

func TestHeadlessWorktreeReviewFailureRefusesAutoApplyAndPassAllows(t *testing.T) {
	for _, tc := range []struct {
		name     string
		pass     bool
		wantCode int
		wantOrig string
	}{
		{name: "fail-refuses", pass: false, wantCode: 1, wantOrig: "package wsrev\nfunc Val() int { return 1 }\n"},
		{name: "pass-applies", pass: true, wantCode: 0, wantOrig: "package wsrev\nfunc Val() int { return 2 }\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := t.TempDir()
			if r, err := filepath.EvalSymlinks(repo); err == nil {
				repo = r
			}
			for k, v := range map[string]string{
				"go.mod": "module example.com/wsrev\n\ngo 1.24\n",
				"a.go":   "package wsrev\nfunc Val() int { return 1 }\n",
			} {
				if err := os.WriteFile(filepath.Join(repo, k), []byte(v), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			for _, args := range [][]string{
				{"init", "-b", "main"}, {"config", "user.name", "T"}, {"config", "user.email", "t@example.com"}, {"add", "."}, {"commit", "-m", "init"},
			} {
				c := exec.Command("git", args...)
				c.Dir = repo
				if out, err := c.CombinedOutput(); err != nil {
					t.Fatalf("git %v: %v %s", args, err, out)
				}
			}

			home := t.TempDir()
			t.Setenv("SPARROW_HOME", home)
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg"))
			enabled := true
			cfg := pubconfig.Config{
				Workspace: pubconfig.WorkspaceConfig{Mode: "worktree"},
				Review:    pubconfig.ReviewConfig{Enabled: &enabled, Level: "minimal"},
			}
			env, err := run.SetupEnvWithDisabledPluginsAndConfig("fake-model", "", "", "openai", "k", false, true, "", nil, false, run.ToolPolicy{}, repo, nil, &cfg)
			if err != nil {
				t.Fatalf("SetupEnv: %v", err)
			}
			if env.Workspace != nil && env.Workspace.Candidate != nil {
				t.Cleanup(func() { _ = os.RemoveAll(env.Workspace.Candidate.Dir) })
			}
			toolRoot := env.EffectiveToolRoot()
			fp := &reviewFakeProvider{onWrite: func(call int) {
				if tc.pass {
					_ = os.WriteFile(filepath.Join(toolRoot, "a.go"), []byte("package wsrev\nfunc Val() int { return 2 }\n"), 0o644)
					return
				}
				// Broken type fails `go build` even at minimal level; vary comment
				// per turn so retries are not deduped by identical content.
				content := fmt.Sprintf("package wsrev\n// try %d\nfunc Val() int { return \"bad\" }\n", call)
				_ = os.WriteFile(filepath.Join(toolRoot, "a.go"), []byte(content), 0o644)
			}}
			env.Provider = fp
			env.ProviderName = "fake"
			var out, errOut bytes.Buffer
			code := Run(context.Background(), RunParams{
				WorkspaceApply: true,
				Mode:           runtime.PrintMode,
				Env:            env,
				Prompt:         "change Val",
				Model:          "fake-model",
				ThinkingLevel:  "off",
				Review:         pubconfig.ReviewConfig{Enabled: &enabled, Level: "minimal"},
				Approve:        true,
			}, &out, &errOut)
			if code != tc.wantCode {
				t.Fatalf("exit code = %d, want %d; stderr=%s", code, tc.wantCode, errOut.String())
			}
			origBytes, err := os.ReadFile(filepath.Join(repo, "a.go"))
			if err != nil {
				t.Fatal(err)
			}
			if string(origBytes) != tc.wantOrig {
				t.Fatalf("original a.go = %q, want %q; stderr=%s", origBytes, tc.wantOrig, errOut.String())
			}
			if !tc.pass && !strings.Contains(errOut.String(), "refused") {
				t.Fatalf("expected --workspace-apply refusal message on stderr, got %s", errOut.String())
			}
		})
	}
}
