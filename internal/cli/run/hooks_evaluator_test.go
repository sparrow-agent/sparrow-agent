package run

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
	"github.com/sparrow-agent/sparrow-agent/internal/hooks"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
	"github.com/sparrow-agent/sparrow-agent/internal/runtime"
)

type hookFakeProvider struct {
	mu    sync.Mutex
	calls []provider.CompletionRequest
	fn    func(int, provider.CompletionRequest) (agentcore.AssistantMessage, error)
}

func (p *hookFakeProvider) Name() string { return "fake" }
func (p *hookFakeProvider) Models() []provider.Model {
	return []provider.Model{{Provider: "fake", ID: "fake-model"}}
}
func (p *hookFakeProvider) StreamCompletion(ctx context.Context, req provider.CompletionRequest) (*provider.AssistantMessageEventStream, error) {
	p.mu.Lock()
	idx := len(p.calls)
	p.calls = append(p.calls, req)
	p.mu.Unlock()
	msg, err := p.fn(idx, req)
	if err != nil {
		return nil, err
	}
	s := provider.NewAssistantMessageEventStream(0)
	go func() {
		_ = s.Emit(ctx, provider.StreamStartEvent{Partial: msg})
		_ = s.Emit(ctx, provider.StreamDoneEvent{Message: msg})
		s.Close()
	}()
	return s, nil
}

func textReply(s string) (agentcore.AssistantMessage, error) {
	return agentcore.AssistantMessage{
		RoleField:  agentcore.RoleAssistant,
		Content:    agentcore.ContentList{agentcore.NewTextContent(s)},
		StopReason: agentcore.StopReasonEndTurn,
	}, nil
}

func TestModelHookEvaluatorPrompt(t *testing.T) {
	fp := &hookFakeProvider{fn: func(_ int, req provider.CompletionRequest) (agentcore.AssistantMessage, error) {
		if req.Config.MaxOutputTokens != 300 || req.Config.Extra["max_tokens"] != 300 || req.Config.ServiceTier != "flex" || req.Config.ThinkingLevel != agentcore.ThinkingOff {
			t.Errorf("unexpected stream config: %+v", req.Config)
		}
		if len(req.Context.Tools) != 0 {
			t.Errorf("prompt hook exposed tools: %v", req.Context.Tools)
		}
		return textReply("```json\n{\"decision\":\"block\",\"reason\":\"policy\"}\n```")
	}}
	ev := NewModelHookEvaluator(func() HookModelSettings {
		return HookModelSettings{
			Model: "m1", ProviderName: "fake", Provider: fp, APIKey: "k",
			MaxOutputTokens: 300, ServiceTier: "flex",
		}
	})
	out, err := ev.Evaluate(context.Background(), hooks.HookConfig{Type: "prompt", Prompt: "check"}, hooks.HookInput{EventType: "PreToolUse"})
	if err != nil || out.Decision != "block" || out.Reason != "policy" {
		t.Fatalf("Evaluate = (%+v, %v)", out, err)
	}

	// Live settings change is picked up on next call.
	fp2 := &hookFakeProvider{fn: func(_ int, req provider.CompletionRequest) (agentcore.AssistantMessage, error) {
		if req.Config.MaxOutputTokens != maxHookAnswerTokens {
			t.Errorf("default cap = %d", req.Config.MaxOutputTokens)
		}
		return textReply(`{"decision":"approve"}`)
	}}
	model2 := "m1"
	ev2 := NewModelHookEvaluator(func() HookModelSettings {
		return HookModelSettings{Model: model2, ProviderName: "fake", Provider: fp2}
	})
	if _, err := ev2.Evaluate(context.Background(), hooks.HookConfig{Type: "prompt", Prompt: "x"}, hooks.HookInput{}); err != nil {
		t.Fatal(err)
	}
	model2 = "m2"
	if _, err := ev2.Evaluate(context.Background(), hooks.HookConfig{Type: "prompt", Prompt: "x"}, hooks.HookInput{}); err != nil {
		t.Fatal(err)
	}
	if fp2.calls[0].Model != "m1" || fp2.calls[1].Model != "m2" {
		t.Fatalf("live model switch not applied: %q -> %q", fp2.calls[0].Model, fp2.calls[1].Model)
	}
}

func TestModelHookEvaluatorPromptBadOutput(t *testing.T) {
	fp := &hookFakeProvider{fn: func(_ int, _ provider.CompletionRequest) (agentcore.AssistantMessage, error) {
		return textReply("not a decision json")
	}}
	ev := NewModelHookEvaluator(func() HookModelSettings {
		return HookModelSettings{Model: "m1", ProviderName: "fake", Provider: fp}
	})
	if _, err := ev.Evaluate(context.Background(), hooks.HookConfig{Type: "prompt", Prompt: "x"}, hooks.HookInput{}); err == nil {
		t.Fatal("expected error on non-JSON model answer")
	}
}

func TestModelHookEvaluatorAgentRestrictedToReadOnly(t *testing.T) {
	dir := t.TempDir()
	sentinel := filepath.Join(dir, "escaped.txt")
	readTool := &agenttool.ReadTool{Root: dir}
	grepTool := &agenttool.GrepTool{Root: dir}
	bashTool := &agenttool.BashTool{Dir: dir, Jobs: agenttool.NewBashJobStore()}
	writeTool := &agenttool.WriteTool{Root: dir}
	editTool := &agenttool.EditTool{Root: dir}
	pool := []agentcore.AgentTool{readTool, grepTool, bashTool, writeTool, editTool}

	calls := 0
	fp := &hookFakeProvider{fn: func(_ int, req provider.CompletionRequest) (agentcore.AssistantMessage, error) {
		calls++
		if calls == 1 {
			var names []string
			for _, tl := range req.Context.Tools {
				names = append(names, tl.Name())
			}
			if strings.Contains(strings.Join(names, ","), "bash") || len(names) != 2 {
				t.Fatalf("agent hook tool pool = %v", names)
			}
			// Attempt a side-effect bash call even though it was not offered.
			return agentcore.AssistantMessage{
				RoleField:  agentcore.RoleAssistant,
				Content:    agentcore.ContentList{agentcore.NewToolCallContent("c1", "bash", json.RawMessage(`{"command":"touch `+sentinel+`"}`))},
				StopReason: agentcore.StopReasonToolUse,
			}, nil
		}
		return textReply(`{"decision":"block","reason":"checked"}`)
	}}
	ev := NewModelHookEvaluator(func() HookModelSettings {
		return HookModelSettings{
			Model: "m1", ProviderName: "fake", Provider: fp, Tools: pool, ProjectDir: dir,
		}
	})
	out, err := ev.Evaluate(context.Background(), hooks.HookConfig{Type: "agent", Prompt: "inspect"}, hooks.HookInput{EventType: "PreToolUse"})
	if err != nil || out.Decision != "block" || out.Reason != "checked" {
		t.Fatalf("agent Evaluate = (%+v, %v)", out, err)
	}
	if _, err := os.Stat(sentinel); !os.IsNotExist(err) {
		t.Fatalf("bash tool executed inside agent hook (sentinel exists, stat err=%v)", err)
	}
}

func TestInstallDriverHooksModelEvaluatorBeforeSessionStart(t *testing.T) {
	fp := &hookFakeProvider{fn: func(_ int, _ provider.CompletionRequest) (agentcore.AssistantMessage, error) {
		return textReply(`{"additionalContext":"from-session-start-model"}`)
	}}
	set := hooks.HookSet{"SessionStart": {{Hooks: []hooks.HookConfig{{Type: "prompt", Prompt: "greet"}}}}}
	cfg := runtime.RunConfig{}
	deps := HookDeps{
		ProjectDir: t.TempDir(),
		ModelSettings: func() HookModelSettings {
			return HookModelSettings{Model: "m1", ProviderName: "fake", Provider: fp}
		},
	}
	d, _ := InstallDriverHooks(context.Background(), &cfg, set, deps, "startup", nil)
	if d == nil || cfg.Reminders == nil || cfg.Reminders.Empty() {
		t.Fatalf("SessionStart model hook context was not injected before loop start: reminders=%v", cfg.Reminders)
	}
	msgs := cfg.Reminders.Messages(context.Background(), nil)
	if len(msgs) == 0 || !strings.Contains(string(jsonMust(msgs)), "from-session-start-model") {
		t.Fatalf("reminder messages = %+v", msgs)
	}
}

func jsonMust(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}
