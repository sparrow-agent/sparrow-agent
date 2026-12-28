package run

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	pubconfig "github.com/sparrow-agent/sparrow-agent/config"
	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	cliConfig "github.com/sparrow-agent/sparrow-agent/internal/cli/config"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
	"github.com/sparrow-agent/sparrow-agent/internal/runtime"
	"github.com/sparrow-agent/sparrow-agent/internal/swarm"
)

func TestBuildTaskRunConfigInheritAndThinkingOverride(t *testing.T) {
	sub := &subagentRuntimeConfig{
		model: "m1", providerName: "p1", thinkingLevel: agentcore.ThinkingLow,
		contextWindow: 50000, temperature: floatPtrRun(0.2),
	}
	resolver := swarm.NewLLMResolver(func() swarm.ParentLLM {
		sub.mu.RLock()
		defer sub.mu.RUnlock()
		return swarm.ParentLLM{Model: sub.model, ProviderName: sub.providerName, ThinkingLevel: sub.thinkingLevel, ContextWindow: sub.contextWindow}
	}, pubconfig.Config{}, func(string) string { return "" })

	for _, model := range []string{"inherit @high", "auto@high"} {
		cfg, err := sub.buildTaskRunConfig(t.TempDir(), ToolPolicy{}, runtime.SubAgentModelRequest{Model: model}, resolver)
		if err != nil || cfg.Temperature == nil || *cfg.Temperature != 0.2 || cfg.ThinkingLevel != agentcore.ThinkingHigh {
			t.Fatalf("%s: %+v %v", model, cfg, err)
		}
	}
	base, err := sub.buildTaskRunConfig(t.TempDir(), ToolPolicy{}, runtime.SubAgentModelRequest{}, resolver)
	if err != nil {
		t.Fatal(err)
	}
	if base.Model != "m1" || base.ThinkingLevel != agentcore.ThinkingLow {
		t.Fatalf("plain inherit base = %+v", base)
	}

	cfg, err := sub.buildTaskRunConfig(t.TempDir(), ToolPolicy{}, runtime.SubAgentModelRequest{ThinkingLevel: "high"}, resolver)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Model != "m1" || cfg.ThinkingLevel != agentcore.ThinkingHigh || cfg.ContextWindow != 50000 {
		t.Fatalf("thinking-only override lost inheritance: model=%s think=%s cw=%d", cfg.Model, cfg.ThinkingLevel, cfg.ContextWindow)
	}
	if cfg.Temperature == nil || *cfg.Temperature != 0.2 {
		t.Fatal("thinking-only override dropped subCtx sampling params")
	}
}

func TestBuildTaskRunConfigModelOverridePreservesChildRegistry(t *testing.T) {
	sub := &subagentRuntimeConfig{
		model: "m1", providerName: "openai", thinkingLevel: agentcore.ThinkingMedium,
		contextWindow: 128000, workingDir: t.TempDir(),
	}
	resolver := swarm.NewLLMResolver(func() swarm.ParentLLM {
		return swarm.ParentLLM{Model: "m1", ProviderName: "openai", ThinkingLevel: agentcore.ThinkingMedium}
	}, pubconfig.Config{}, func(string) string { return "" })
	resolver.SetStreamOverrideForTest(func(res swarm.ResolvedLLM) provider.StreamFn {
		return func(context.Context, string, provider.LlmContext, provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
			return nil, nil
		}
	})
	cfg, err := sub.buildTaskRunConfig(t.TempDir(), ToolPolicy{}, runtime.SubAgentModelRequest{Provider: "testprov", Model: "custom-m"}, resolver)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Model != "custom-m" || cfg.Batch.ToolExecutorConfig.Registry == nil {
		t.Fatalf("override RunConfig = model=%q registry=%v", cfg.Model, cfg.Batch.ToolExecutorConfig.Registry)
	}
	for _, tl := range cfg.Batch.ToolExecutorConfig.Registry.List() {
		if tl.Name() == "task" {
			t.Fatal("child registry contains nested task tool")
		}
	}
}

func TestTaskSchemaHasModelFields(t *testing.T) {
	sub := &subagentRuntimeConfig{model: "m", providerName: "p"}
	tool := runtime.NewTaskToolWithOptions(func() runtime.RunConfig { return sub.buildRunConfig(t.TempDir(), ToolPolicy{}) }, nil, runtime.TaskToolOptions{
		ResolveRunConfig: func(runtime.SubAgentModelRequest) (runtime.RunConfig, error) { return runtime.RunConfig{}, nil },
	})
	s := string(tool.Schema())
	for _, field := range []string{`"model"`, `"connection"`, `"thinking_level"`} {
		if !strings.Contains(s, field) {
			t.Fatalf("task schema missing %s: %s", field, s)
		}
	}
}

func TestResolveMaxWorkersPrecedence(t *testing.T) {
	if got := resolveMaxWorkers(func(string) string { return "9" }, 3); got != 9 {
		t.Fatalf("env max workers = %d", got)
	}
	if got := resolveMaxWorkers(func(string) string { return "bad" }, 5); got != 5 {
		t.Fatalf("invalid env should fall back to config max_workers, got %d", got)
	}
	if got := resolveMaxWorkers(func(string) string { return "" }, 0); got != runtime.DefaultMaxSubagents {
		t.Fatalf("default max workers = %d", got)
	}
}

func TestSetupEnvExplicitConfigSkipsHostSwarmWorkers(t *testing.T) {
	home := t.TempDir()
	t.Setenv("SPARROW_HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	t.Setenv("SPARROW_MAX_SUBAGENTS", "")
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte("[swarm]\nmax_workers = 9\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	override := cliConfig.FileConfig{Swarm: pubconfig.SwarmSettings{MaxWorkers: 3}}
	env, err := SetupEnvWithDisabledPluginsAndConfig("gpt-4o", "", "", "openai", "k", false, true, "", nil, false, ToolPolicy{}, t.TempDir(), nil, &override)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if env.BashJobs != nil {
			env.BashJobs.KillAll()
		}
	}()
	if env.subagentCtx == nil || env.subagentCtx.maxWorkers != 3 {
		t.Fatalf("expected explicit config max_workers=3, got %+v", env.subagentCtx)
	}
}

func TestSetSubagentRoutingUpdatesSubCtx(t *testing.T) {
	e := &Env{subagentCtx: &subagentRuntimeConfig{baseURL: "https://old.example/v1", protocol: "openai"}}
	e.SetSubagentRouting("https://new.example/v1", "anthropic", true)
	if !e.subagentCtx.provExplicit || e.subagentCtx.baseURL != "https://new.example/v1" || e.subagentCtx.protocol != "anthropic" {
		t.Fatalf("SetSubagentRouting did not update subCtx: %+v", e.subagentCtx)
	}
}

func floatPtrRun(f float64) *float64 { return &f }

func TestSettingsOnlyChildRouting(t *testing.T) {
	t.Setenv("SPARROW_HOME", t.TempDir())
	t.Setenv("OPENAI_API_KEY", "openai-env")
	for _, tc := range []struct {
		name, provider, protocol, entryProvider, entryURL, requestProvider, wantProvider, wantKey string
	}{
		{name: "explicit", provider: "openrouter", wantProvider: "openrouter", wantKey: "parent"},
		{name: "protocol only", protocol: "anthropic", wantProvider: "anthropic", wantKey: "parent"},
		{name: "inferred", wantProvider: "openai", wantKey: "openai-env"},
		{name: "entry wins", provider: "openrouter", entryProvider: "openai", wantProvider: "openai", wantKey: "openai-env"},
		{name: "request wins", provider: "openrouter", requestProvider: "openai", wantProvider: "openai", wantKey: "openai-env"},
		{name: "other endpoint", provider: "openai", entryProvider: "openai", entryURL: "https://other.example/v1", wantProvider: "openai", wantKey: "openai-env"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := cliConfig.FileConfig{Models: []pubconfig.ModelEntry{{ID: "gpt-4o", Provider: tc.entryProvider, BaseURL: tc.entryURL, MaxOutputTokens: 1024}}}
			env, err := SetupEnvWithDisabledPluginsAndConfig("claude-sonnet-4-5", "", tc.protocol, tc.provider, "parent", false, true, "", nil, false, ToolPolicy{}, t.TempDir(), nil, &cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer env.CloseSwarm(nil)
			defer env.CloseSemantic()
			got, err := env.Resolver.Resolve(swarm.ModelRequest{Model: "gpt-4o", Provider: tc.requestProvider})
			if err != nil {
				t.Fatal(err)
			}
			if got.ProviderName != tc.wantProvider || got.Protocol != tc.protocol || got.BaseURL != tc.entryURL || got.MaxOutputTokens != 1024 || got.GetAPIKey(t.Context(), got.ProviderName) != tc.wantKey {
				t.Fatalf("unexpected child route or key for %s (%s, %s)", got.ProviderName, got.Protocol, got.BaseURL)
			}
		})
	}
}
