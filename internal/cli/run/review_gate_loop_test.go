package run_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
	"github.com/sparrow-agent/sparrow-agent/internal/cli"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/goal"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/run"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
	"github.com/sparrow-agent/sparrow-agent/internal/runtime"
)

func setupLoopGateRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if r, err := filepath.EvalSymlinks(dir); err == nil {
		dir = r
	}
	files := map[string]string{
		"go.mod":       "module example.com/loopgate\n\ngo 1.24\n",
		"math.go":      "package loopgate\nfunc Add(a, b int) int { return a + b }\n",
		"math_test.go": "package loopgate\nimport \"testing\"\nfunc TestAdd(t *testing.T) { if Add(2, 3) != 5 { t.Fatal(\"bad\") } }\n",
	}
	for k, v := range files {
		if err := os.WriteFile(filepath.Join(dir, k), []byte(v), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{
		{"init", "-b", "main"},
		{"config", "user.name", "T"},
		{"config", "user.email", "t@example.com"},
		{"add", "."},
		{"commit", "-m", "init"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	return dir
}

func scriptedStreamFn(fn func(call int, llm provider.LlmContext) string) provider.StreamFn {
	calls := 0
	return func(ctx context.Context, model string, llm provider.LlmContext, cfg provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		calls++
		text := fn(calls, llm)
		msg := agentcore.AssistantMessage{
			RoleField:  agentcore.RoleAssistant,
			Content:    agentcore.ContentList{agentcore.NewTextContent(text)},
			StopReason: agentcore.StopReasonEndTurn,
			Usage:      &agentcore.Usage{InputTokens: 100, OutputTokens: 600},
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
}

func TestReviewGateLoopSteerAndReminderPrecedeGateAndGateStillRuns(t *testing.T) {
	dir := setupLoopGateRepo(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	gateSess := run.NewReviewGateSession(true, "standard", dir, nil, func() bool { return true })
	q := &cli.Steering{}
	q.Submit("/steer remember steer priority")

	reminderDue := true
	cfg := runtime.RunConfig{
		LoopConfig: runtime.LoopConfig{
			Model: "fake-model",
			Stream: scriptedStreamFn(func(call int, llm provider.LlmContext) string {
				last := agentcore.ContentToText(llm.Messages[len(llm.Messages)-1].(agentcore.UserMessage).Content)
				switch call {
				case 1:
					if !strings.Contains(last, "start task") {
						t.Errorf("call 1 last user = %q", last)
					}
					_ = os.WriteFile(filepath.Join(dir, "math.go"), []byte("package loopgate\nfunc Add(a, b int) int { return a - b }\n"), 0o644)
				case 2:
					if !strings.Contains(last, "remember steer priority") {
						t.Errorf("steer must be delivered first, got %q", last)
					}
				case 3:
					if !strings.Contains(last, "scheduled reminder due") {
						t.Errorf("reminder must be delivered before gate bounce, got %q", last)
					}
					// Still broken after reminders -> gate must bounce next.
					_ = os.WriteFile(filepath.Join(dir, "math.go"), []byte("package loopgate\n// after reminders\nfunc Add(a, b int) int { return a - b }\n"), 0o644)
				case 4:
					if !strings.Contains(last, "delivery verification gate failed") {
						t.Errorf("expected gate remediation prompt after reminders, got %q", last)
					}
					_ = os.WriteFile(filepath.Join(dir, "math.go"), []byte("package loopgate\nfunc Add(a, b int) int { return b + a }\n"), 0o644)
				}
				return "ok"
			}),
		},
		GetFollowUpMessages: func(ctx context.Context, ac *agentcore.AgentContext) []agentcore.AgentMessage {
			if !reminderDue {
				return nil
			}
			reminderDue = false
			return []agentcore.AgentMessage{agentcore.UserMessage{
				RoleField: agentcore.RoleUser,
				Content:   agentcore.ContentList{agentcore.NewTextContent("scheduled reminder due")},
			}}
		},
	}
	gateSess.Install(&cfg)
	q.Install(&cfg)

	ac := &agentcore.AgentContext{SystemPrompt: "sys", Messages: agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("start task")}},
	}}
	gateSess.BeginRun(ctx)
	stream := runtime.StartRun(ctx, ac, cfg)
	_, err := runtime.DrainStream(ctx, stream, runtime.StreamHandler{})
	if err != nil {
		t.Fatalf("DrainStream: %v", err)
	}
	if !strings.Contains(gateSess.LastSummary(), "✓ Verified:") {
		t.Fatalf("expected verified summary after gate bounce following steer/reminder, got %q", gateSess.LastSummary())
	}
	if gateSess.VerificationFailed() {
		t.Fatal("unexpected verification failure")
	}
}

func TestReviewGateWithGoalBudgetExhaustionStopsWithoutInfiniteLoop(t *testing.T) {
	dir := setupLoopGateRepo(t)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	gateSess := run.NewReviewGateSession(true, "standard", dir, nil, func() bool { return true })
	calls := 0
	cfg := runtime.RunConfig{
		LoopConfig: runtime.LoopConfig{
			Model: "fake-model",
			Stream: scriptedStreamFn(func(call int, llm provider.LlmContext) string {
				calls++
				// Modify file once on call 1 so gate would have work to do if goal
				// ever let the loop reach OnStop.
				if call == 1 {
					_ = os.WriteFile(filepath.Join(dir, "math.go"), []byte("package loopgate\nfunc Add(a, b int) int { return a - b }\n"), 0o644)
				}
				return "working on goal"
			}),
		},
	}
	gateSess.Install(&cfg)
	var mode goal.Mode
	mode.State = agenttool.NewGoalState()
	_, prompt := mode.Command("/goal --tokens 1000 finish arithmetic")
	ac := &agentcore.AgentContext{SystemPrompt: "sys", Messages: agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent(prompt)}},
	}}
	mode.Configure(&cfg, ac)
	gateSess.BeginRun(ctx)
	stream := runtime.StartRun(ctx, ac, cfg)
	_, err := runtime.DrainStream(ctx, stream, runtime.StreamHandler{})
	if err != nil {
		t.Fatalf("DrainStream: %v", err)
	}
	if calls > 5 {
		t.Fatalf("goal + review loop ran too many turns (%d); expected budget stop around 2", calls)
	}
	if notice := mode.Finish(); notice == "" {
		t.Fatalf("expected goal budget outcome notice, got empty")
	}
}
