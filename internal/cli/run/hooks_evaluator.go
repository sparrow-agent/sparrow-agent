package run

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
	"github.com/sparrow-agent/sparrow-agent/internal/hooks"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
	"github.com/sparrow-agent/sparrow-agent/internal/runtime"
)

const maxHookAnswerTokens = 512

// HookModelSettings is the live model/tool binding read on every model-hook
// evaluation. Tools is the candidate pool for "agent" hooks; only built-in
// read-only inspection tools are ever exposed to the child.
type HookModelSettings struct {
	Model           string
	ProviderName    string
	Provider        provider.Provider
	APIKey          string
	GetAPIKey       func(ctx context.Context, providerName string) string
	MaxOutputTokens int
	ServiceTier     string
	ContextWindow   int
	ProjectDir      string
	Tools           []agentcore.AgentTool
}

// ModelHookEvaluator evaluates prompt and agent hooks against the live model.
type ModelHookEvaluator struct {
	Settings func() HookModelSettings
}

// InstallModelEvaluator attaches a live model evaluator to d. A nil dispatcher
// is a no-op; a nil settings callback leaves evaluations failing open.
func InstallModelEvaluator(d *hooks.Dispatcher, settings func() HookModelSettings) {
	if d == nil {
		return
	}
	d.SetEvaluator(NewModelHookEvaluator(settings))
}

func NewModelHookEvaluator(settings func() HookModelSettings) *ModelHookEvaluator {
	return &ModelHookEvaluator{Settings: settings}
}

func (e *ModelHookEvaluator) Evaluate(ctx context.Context, h hooks.HookConfig, input hooks.HookInput) (hooks.HookOutput, error) {
	if e == nil || e.Settings == nil {
		return hooks.HookOutput{}, errors.New("model hook evaluator has no model settings")
	}
	s := e.Settings()
	if s.Provider == nil {
		return hooks.HookOutput{}, errors.New("model hook evaluator: no provider configured")
	}
	if strings.TrimSpace(s.Model) == "" {
		return hooks.HookOutput{}, errors.New("model hook evaluator: no model configured")
	}
	runCtx, cancel := context.WithTimeout(ctx, time.Duration(h.TimeoutSeconds())*time.Second)
	defer cancel()
	if h.EffectiveType() == hooks.AgentType {
		return e.evaluateAgent(runCtx, s, h, input)
	}
	return e.evaluatePrompt(runCtx, s, h, input)
}

const hookAnswerSystemPrompt = `You are evaluating a lifecycle hook for a coding agent.
Decide how the agent should handle the event described by the user message and answer with ONLY a JSON object, no prose and no code fences.
The object may contain:
  "decision": "approve" to allow the event, or "block" to stop it;
  "reason": short explanation shown to the user when you block;
  "additionalContext": extra guidance to inject into the agent's context;
  "updatedInput": a replacement JSON object for the tool arguments (PreToolUse only).
Use "approve" unless the hook instruction clearly requires blocking.`

func hookUserMessage(h hooks.HookConfig, input hooks.HookInput) string {
	return strings.TrimSpace(h.Prompt) + "\n\nEvent payload (JSON):\n" + hooks.MarshalHookInput(input)
}

func hookOutputCap(s HookModelSettings) int {
	maxTokens := maxHookAnswerTokens
	if s.MaxOutputTokens > 0 && s.MaxOutputTokens < maxTokens {
		maxTokens = s.MaxOutputTokens
	}
	return maxTokens
}

func (e *ModelHookEvaluator) evaluatePrompt(ctx context.Context, s HookModelSettings, h hooks.HookConfig, input hooks.HookInput) (hooks.HookOutput, error) {
	maxTokens := hookOutputCap(s)
	apiKey, oauth := provider.StreamKey(ctx, s.ProviderName, s.APIKey, s.GetAPIKey)
	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := provider.StreamFnFromProvider(s.Provider)(streamCtx, s.Model, provider.LlmContext{
		SystemPrompt: hookAnswerSystemPrompt,
		Messages: agentcore.MessageList{
			agentcore.UserMessage{
				RoleField: agentcore.RoleUser,
				Content:   agentcore.ContentList{agentcore.NewTextContent(hookUserMessage(h, input))},
			},
		},
	}, provider.StreamConfig{
		APIKey:          apiKey,
		OAuth:           oauth,
		ThinkingLevel:   agentcore.ThinkingOff,
		MaxOutputTokens: maxTokens,
		ServiceTier:     s.ServiceTier,
		Extra:           map[string]any{"max_tokens": maxTokens},
	})
	if err != nil {
		return hooks.HookOutput{}, fmt.Errorf("build hook request: %w", err)
	}
	for range stream.Events() {
	}
	final, resErr := stream.Result(streamCtx)
	if resErr != nil {
		return hooks.HookOutput{}, fmt.Errorf("hook request: %w", resErr)
	}
	switch final.StopReason {
	case agentcore.StopReasonAborted:
		return hooks.HookOutput{}, fmt.Errorf("hook evaluation aborted: %s", final.ErrorMessage)
	case agentcore.StopReasonError:
		return hooks.HookOutput{}, fmt.Errorf("hook evaluation failed: %s", final.ErrorMessage)
	}
	out, ok := hooks.ParseModelOutput(agentcore.ContentToText(final.Content))
	if !ok {
		return hooks.HookOutput{}, fmt.Errorf("hook model answer was not a JSON decision: %s", compactHookLine(agentcore.ContentToText(final.Content), 120))
	}
	return out, nil
}

// readOnlyHookTools filters to built-in read-only inspection tools. Side-effect
// tools (bash/write/edit), delegation, scheduling and plugin tools never reach
// the agent hook child, so hook evaluation cannot cross the approval gate.
func readOnlyHookTools(tools []agentcore.AgentTool) []agentcore.AgentTool {
	var out []agentcore.AgentTool
	for _, t := range tools {
		switch t.(type) {
		case *agenttool.ReadTool, *agenttool.GrepTool, *agenttool.FindTool, *agenttool.LsTool:
			out = append(out, t)
		}
	}
	return out
}

func (e *ModelHookEvaluator) evaluateAgent(ctx context.Context, s HookModelSettings, h hooks.HookConfig, input hooks.HookInput) (hooks.HookOutput, error) {
	tools := readOnlyHookTools(s.Tools)
	maxTokens := hookOutputCap(s)
	baseStream := provider.StreamFnFromProvider(s.Provider)
	getKey := s.GetAPIKey
	if getKey == nil && s.APIKey != "" {
		staticKey := s.APIKey
		getKey = func(context.Context, string) string { return staticKey }
	}
	runCfg := runtime.RunConfig{
		LoopConfig: runtime.LoopConfig{
			Model:         s.Model,
			Provider:      s.ProviderName,
			Stream:        cappedHookStream(baseStream, maxTokens),
			APIKey:        s.APIKey,
			GetAPIKey:     getKey,
			ThinkingLevel: agentcore.ThinkingOff,
			ContextWindow: s.ContextWindow,
		},
		Batch: agenttool.BatchConfig{
			ToolExecutorConfig: agenttool.ToolExecutorConfig{
				Registry:       ToolRegistry(tools),
				BeforeToolCall: allowReadOnlyHookTools,
			},
		},
	}
	// No hooks are installed on this child RunConfig, so neither PreToolUse nor
	// SubagentStop can recursively trigger model hooks.
	text, err := runtime.RunSubAgentOnce(ctx, hookAnswerSystemPrompt, hookUserMessage(h, input), tools, runCfg)
	if err != nil {
		return hooks.HookOutput{}, fmt.Errorf("agent hook failed: %w", err)
	}
	out, ok := hooks.ParseModelOutput(text)
	if !ok {
		return hooks.HookOutput{}, fmt.Errorf("agent hook answer was not a JSON decision: %s", compactHookLine(text, 120))
	}
	return out, nil
}

func allowReadOnlyHookTools(_ context.Context, call agentcore.AgentToolCall) *agentcore.BeforeToolCallDecision {
	switch call.Name {
	case "read", "grep", "find", "ls":
		return nil
	default:
		content := agentcore.ContentList{agentcore.NewTextContent("tool " + call.Name + " is not available to read-only agent hooks")}
		return &agentcore.BeforeToolCallDecision{Block: true, Content: &content}
	}
}

func cappedHookStream(base provider.StreamFn, maxTokens int) provider.StreamFn {
	if base == nil {
		return nil
	}
	return func(ctx context.Context, model string, lc provider.LlmContext, cfg provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		if cfg.MaxOutputTokens <= 0 || cfg.MaxOutputTokens > maxTokens {
			cfg.MaxOutputTokens = maxTokens
		}
		extra := make(map[string]any, len(cfg.Extra)+1)
		for k, v := range cfg.Extra {
			extra[k] = v
		}
		extra["max_tokens"] = cfg.MaxOutputTokens
		cfg.Extra = extra
		return base(ctx, model, lc, cfg)
	}
}
