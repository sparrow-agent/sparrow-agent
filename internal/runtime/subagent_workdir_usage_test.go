package runtime

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
	"github.com/sparrow-agent/sparrow-agent/internal/compaction"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
)

func usageTextTurn(text string, u agentcore.Usage) fauxTurn {
	partial := agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant}
	withText := partial
	withText.Content = agentcore.ContentList{agentcore.NewTextContent(text)}
	final := withText
	final.StopReason = agentcore.StopReasonEndTurn
	uc := u
	final.Usage = &uc
	return fauxTurn{
		provider.StreamStartEvent{Partial: partial},
		provider.StreamTextEvent{Partial: withText},
		provider.StreamDoneEvent{Message: final},
	}
}

func usageToolTurn(id, name, args string, u agentcore.Usage) fauxTurn {
	partial := agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant}
	withCall := partial
	withCall.Content = agentcore.ContentList{agentcore.NewToolCallContent(id, name, json.RawMessage(args))}
	final := withCall
	final.StopReason = agentcore.StopReasonToolUse
	uc := u
	final.Usage = &uc
	return fauxTurn{
		provider.StreamStartEvent{Partial: partial},
		provider.StreamToolCallEvent{Partial: withCall},
		provider.StreamDoneEvent{Message: final},
	}
}

func TestBuildSubAgentSystemPrompt(t *testing.T) {
	t.Run("empty workingDir returns basePrompt verbatim", func(t *testing.T) {
		got, err := BuildSubAgentSystemPrompt("base", "")
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if got != "base" {
			t.Fatalf("got %q, want base", got)
		}
	})

	t.Run("injects Environment and AGENTS.md", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte("rule-alpha"), 0o644); err != nil {
			t.Fatal(err)
		}
		got, err := BuildSubAgentSystemPrompt("child role", dir)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if !strings.HasPrefix(got, "child role\n\nEnvironment:\n- Working directory: "+filepath.Clean(dir)) {
			t.Fatalf("unexpected prefix: %q", got)
		}
		if !strings.Contains(got, "rule-alpha") {
			t.Fatalf("missing AGENTS.md content: %q", got)
		}
	})

	t.Run("empty basePrompt omits DefaultBaseInstruction and taskGuide", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte("child-only"), 0o644); err != nil {
			t.Fatal(err)
		}
		got, err := BuildSubAgentSystemPrompt("", dir)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if !strings.HasPrefix(got, "Environment:\n- Working directory: "+filepath.Clean(dir)) {
			t.Fatalf("unexpected prompt: %q", got)
		}
		if strings.Contains(got, DefaultBaseInstruction) || strings.Contains(got, "task tool") {
			t.Fatalf("empty basePrompt must not inject DefaultBaseInstruction/taskGuide: %q", got)
		}
		if !strings.Contains(got, "child-only") {
			t.Fatalf("missing AGENTS.md content: %q", got)
		}
	})

	t.Run("idempotent when Environment block already present", func(t *testing.T) {
		dir := t.TempDir()
		withEnv := "role\n\nEnvironment:\n- Working directory: /existing"
		got, err := BuildSubAgentSystemPrompt(withEnv, dir)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if got != withEnv {
			t.Fatalf("got %q, want unchanged %q", got, withEnv)
		}
		prefixEnv := "Environment:\n- Working directory: /existing"
		got, err = BuildSubAgentSystemPrompt(prefixEnv, dir)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if got != prefixEnv {
			t.Fatalf("got %q, want unchanged %q", got, prefixEnv)
		}
	})

	t.Run("propagates non-ErrNotExist error portably", func(t *testing.T) {
		dir := t.TempDir()
		// A directory named AGENTS.md causes os.ReadFile to fail on both Unix and Windows.
		if err := os.Mkdir(filepath.Join(dir, "AGENTS.md"), 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := BuildSubAgentSystemPrompt("role", dir); err == nil {
			t.Fatal("expected error when AGENTS.md cannot be read, got nil")
		}
	})
}

func TestSubAgentUsageAggregatesMultiTurnAndCompaction(t *testing.T) {
	u1 := agentcore.Usage{InputTokens: 100, OutputTokens: 20, CacheReadTokens: 10, CacheWriteTokens: 5, EstimatedCostUSD: 0.01}
	u2 := agentcore.Usage{InputTokens: 200, OutputTokens: 40, CacheReadTokens: 20, CacheWriteTokens: 8, EstimatedCostUSD: 0.02}
	u3 := agentcore.Usage{InputTokens: 300, OutputTokens: 60, CacheReadTokens: 30, CacheWriteTokens: 12, EstimatedCostUSD: 0.03}

	child := &fauxProvider{
		name:   "faux-prov",
		models: []provider.Model{{Provider: "faux-prov", ID: "faux-model"}},
		turns: []fauxTurn{
			usageToolTurn("t1", "noop", `{}`, u1),
			usageToolTurn("t2", "noop", `{}`, u2),
			usageTextTurn("all done", u3),
		},
	}

	var gotUsage SubAgentUsage
	var gotErr error
	var gotID, gotDesc string
	tool := NewTaskToolWithOptions(func() RunConfig {
		cfg := newFauxRunCfg(child, echoTool("noop", agentcore.ToolExecutionParallel, false))
		cfg.Provider = "faux-prov"
		cfg.Model = "faux-model"
		return cfg
	}, nil, TaskToolOptions{
		OnUsage: func(_ context.Context, id, desc string, u SubAgentUsage, err error) {
			gotID, gotDesc, gotUsage, gotErr = id, desc, u, err
		},
	})

	if _, err := tool.Execute(context.Background(), "parent-call-1", json.RawMessage(`{"description":"three turns","prompt":"go"}`), nil); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if gotErr != nil || gotID != "parent-call-1" || gotDesc != "three turns" {
		t.Fatalf("OnUsage meta = (%q, %q, %v)", gotID, gotDesc, gotErr)
	}
	if gotUsage.Turns != 3 {
		t.Fatalf("Turns = %d, want 3", gotUsage.Turns)
	}
	if gotUsage.InputTokens != 600 || gotUsage.OutputTokens != 120 || gotUsage.CacheReadTokens != 60 || gotUsage.CacheWriteTokens != 25 {
		t.Fatalf("aggregated tokens = %+v, want in=600 out=120 cr=60 cw=25", gotUsage)
	}
	if math.Abs(gotUsage.EstimatedCostUSD-0.06) > 1e-9 {
		t.Fatalf("EstimatedCostUSD = %v, want 0.06", gotUsage.EstimatedCostUSD)
	}
	if gotUsage.Provider != "faux-prov" || gotUsage.Model != "faux-model" {
		t.Fatalf("provider/model = (%q, %q)", gotUsage.Provider, gotUsage.Model)
	}

	// Compaction summary usage inside child run is also accumulated.
	t.Run("includes compaction usage", func(t *testing.T) {
		bigResult := strings.Repeat("x", 12000)
		bigTool := execTool{
			name: "big",
			run: func(context.Context, string, json.RawMessage, agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
				return agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent(bigResult)}}, nil
			},
		}
		p := &fauxProvider{
			name:   "faux-c",
			models: []provider.Model{{Provider: "faux-c", ID: "c-model"}},
			turns: []fauxTurn{
				usageToolTurn("b1", "big", `{}`, u1),
				usageTextTurn("compacted done", u2),
			},
		}
		compUsage := agentcore.Usage{InputTokens: 50, OutputTokens: 15, CacheReadTokens: 7, CacheWriteTokens: 3, EstimatedCostUSD: 0.005}
		summaryFn := func(ctx context.Context, _ string, _ provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
			uc := compUsage
			msg := agentcore.AssistantMessage{
				RoleField:  agentcore.RoleAssistant,
				StopReason: agentcore.StopReasonEndTurn,
				Content:    agentcore.ContentList{agentcore.NewTextContent("## Summary\ncompact")},
				Usage:      &uc,
			}
			s := provider.NewAssistantMessageEventStream(0)
			go func() { _ = s.Emit(ctx, provider.StreamDoneEvent{Message: msg}); s.Close() }()
			return s, nil
		}

		reg := agenttool.NewToolRegistry()
		_ = reg.Register(bigTool)
		cfg := RunConfig{
			LoopConfig: LoopConfig{
				Model:         "c-model",
				Provider:      "faux-c",
				Stream:        provider.StreamFnFromProvider(p),
				SummaryStream: summaryFn,
				ContextWindow: 1500,
				Compaction: compaction.CompactionSettings{
					Enabled:          true,
					ReserveTokens:    200,
					KeepRecentTokens: 100,
				},
			},
			Batch: agenttool.BatchConfig{ToolExecutorConfig: agenttool.ToolExecutorConfig{Registry: reg}},
		}
		_, gotU, err := RunSubAgentOnceWithUsage(context.Background(), "sys", "start", []agentcore.AgentTool{bigTool}, cfg)
		if err != nil {
			t.Fatalf("RunSubAgentOnceWithUsage: %v", err)
		}
		if gotU.Turns != 2 {
			t.Fatalf("Turns = %d, want 2", gotU.Turns)
		}
		wantIn := u1.InputTokens + u2.InputTokens + compUsage.InputTokens
		wantOut := u1.OutputTokens + u2.OutputTokens + compUsage.OutputTokens
		wantCR := u1.CacheReadTokens + u2.CacheReadTokens + compUsage.CacheReadTokens
		wantCW := u1.CacheWriteTokens + u2.CacheWriteTokens + compUsage.CacheWriteTokens
		wantCost := u1.EstimatedCostUSD + u2.EstimatedCostUSD + compUsage.EstimatedCostUSD
		if gotU.InputTokens != wantIn || gotU.OutputTokens != wantOut || gotU.CacheReadTokens != wantCR || gotU.CacheWriteTokens != wantCW || math.Abs(gotU.EstimatedCostUSD-wantCost) > 1e-9 {
			t.Fatalf("compaction usage = %+v, want in=%d out=%d cr=%d cw=%d cost=%v", gotU, wantIn, wantOut, wantCR, wantCW, wantCost)
		}
	})
}

func TestSubAgentProgressUsesRealTokensOnceAvailable(t *testing.T) {
	child := &fauxProvider{
		name:   "faux",
		models: []provider.Model{{Provider: "faux", ID: "faux"}},
		turns: []fauxTurn{
			usageToolTurn("t1", "noop", `{}`, agentcore.Usage{InputTokens: 10, OutputTokens: 77}),
			usageTextTurn("done", agentcore.Usage{InputTokens: 10, OutputTokens: 23}),
		},
	}
	tool := NewTaskTool(func() RunConfig {
		return newFauxRunCfg(child, echoTool("noop", agentcore.ToolExecutionParallel, false))
	}, nil)

	var mu sync.Mutex
	var events []agentcore.SubAgentProgressEvent
	ctx := agentcore.WithProgressEmitter(context.Background(), func(_ context.Context, ev agentcore.AgentEvent) error {
		if pe, ok := ev.(agentcore.SubAgentProgressEvent); ok {
			mu.Lock()
			events = append(events, pe)
			mu.Unlock()
		}
		return nil
	})
	if _, err := tool.Execute(ctx, "c1", json.RawMessage(`{"prompt":"go"}`), nil); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	sawExact := false
	for _, ev := range events {
		if ev.Tokens == 77 {
			sawExact = true
		}
	}
	if !sawExact {
		t.Fatalf("expected progress event with exact OutputTokens=77, got %+v", events)
	}
}

func TestSubAgentErrorAndSemaphoreCancelUsageReporting(t *testing.T) {
	t.Run("error after partial usage calls OnUsage", func(t *testing.T) {
		partial := agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant}
		failFinal := partial
		failFinal.StopReason = agentcore.StopReasonError
		failFinal.ErrorMessage = "rate limited"
		failFinal.Usage = &agentcore.Usage{InputTokens: 33, OutputTokens: 11}
		errTurn := fauxTurn{
			provider.StreamStartEvent{Partial: partial},
			provider.StreamDoneEvent{Message: failFinal},
		}
		p := &fauxProvider{
			name:   "faux",
			models: []provider.Model{{Provider: "faux", ID: "faux"}},
			turns:  []fauxTurn{errTurn},
		}
		var gotU SubAgentUsage
		var gotErr error
		called := false
		tool := NewTaskToolWithOptions(func() RunConfig { return newFauxRunCfg(p) }, nil, TaskToolOptions{
			OnUsage: func(_ context.Context, _, _ string, u SubAgentUsage, err error) {
				called = true
				gotU = u
				gotErr = err
			},
		})
		_, err := tool.Execute(context.Background(), "err-1", json.RawMessage(`{"prompt":"go"}`), nil)
		if err == nil || gotErr == nil || !called {
			t.Fatalf("expected error + OnUsage call, got err=%v gotErr=%v called=%v", err, gotErr, called)
		}
		if gotU.InputTokens != 33 || gotU.OutputTokens != 11 || gotU.Turns != 1 {
			t.Fatalf("unexpected partial usage: %+v", gotU)
		}
	})

	t.Run("canceled while queued on semaphore does not call OnUsage", func(t *testing.T) {
		sem := make(chan struct{}, 1)
		sem <- struct{}{} // hold the only slot
		called := false
		tool := NewTaskToolWithOptions(func() RunConfig { return RunConfig{} }, sem, TaskToolOptions{
			OnUsage: func(_ context.Context, _, _ string, _ SubAgentUsage, _ error) {
				called = true
			},
		})
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		_, err := tool.Execute(ctx, "queued-1", json.RawMessage(`{"prompt":"go"}`), nil)
		if err == nil {
			t.Fatal("expected context error while queued on semaphore")
		}
		if called {
			t.Fatal("OnUsage must not be called when child never started")
		}
	})
}
