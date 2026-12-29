package run

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	pubconfig "github.com/sparrow-agent/sparrow-agent/config"
	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/goal"
	"github.com/sparrow-agent/sparrow-agent/internal/compaction"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
	"github.com/sparrow-agent/sparrow-agent/internal/runtime"
	"github.com/sparrow-agent/sparrow-agent/internal/swarm"
	"github.com/sparrow-agent/sparrow-agent/internal/trust"
)

func TestSwarmToolPolicyPlanAndTrustBoundaries(t *testing.T) {
	dir := t.TempDir()
	for _, tool := range ChildToolSet(dir, ToolPolicy{}) {
		switch tool.Name() {
		case "task", "swarm", "swarm_board":
			t.Fatalf("ChildToolSet must exclude %q", tool.Name())
		}
	}
	if !trust.SideEffectTools["swarm"] {
		t.Fatal("swarm must be in trust.SideEffectTools")
	}

	mgr := swarm.NewManager(swarm.ManagerConfig{RepoRoot: dir})
	defer mgr.Close()
	planTools := []agentcore.AgentTool{mgr.Tool(), mgr.CoordinatorBoardTool()}
	m := goal.Mode{Plan: true}
	ac := &agentcore.AgentContext{Tools: planTools}
	cfg := runtime.RunConfig{Batch: agenttool.BatchConfig{ToolExecutorConfig: agenttool.ToolExecutorConfig{Registry: ToolRegistry(planTools)}}}
	m.Configure(&cfg, ac)
	for _, tool := range ac.Tools {
		if tool.Name() == "swarm" || tool.Name() == "swarm_board" {
			t.Fatalf("Plan mode must not expose %q", tool.Name())
		}
	}
}

func TestSwarmWorkerRunConfigInheritsHooksAndFiltersPolicy(t *testing.T) {
	dir := t.TempDir()
	beforeCalled := false
	afterCalled := false
	sub := &subagentRuntimeConfig{
		workingDir:    dir,
		contextWindow: 64000,
		compaction:    compaction.DefaultCompactionSettings,
		beforeToolCall: func(ctx context.Context, call agentcore.AgentToolCall) *agentcore.BeforeToolCallDecision {
			beforeCalled = true
			return nil
		},
		afterToolCall: func(ctx context.Context, call agentcore.AgentToolCall, res agentcore.AgentToolResult, isErr bool) *agentcore.AfterToolCallResult {
			afterCalled = true
			return nil
		},
	}
	mgr := swarm.NewManager(swarm.ManagerConfig{RepoRoot: dir})
	defer mgr.Close()

	baseTools := ChildToolSet(dir, ToolPolicy{})
	candidateTools := append(append([]agentcore.AgentTool(nil), baseTools...),
		mgr.Tool(), mgr.CoordinatorBoardTool())

	cfg := buildSwarmWorkerRunConfig(sub, dir, swarm.ResolvedLLM{Model: "m1", ProviderName: "p1", ContextWindow: 100000}, candidateTools, NewToolPolicy(nil, []string{"swarm_board"}), baseTools)
	if cfg.Batch.BeforeToolCall == nil || cfg.Batch.AfterToolCall == nil {
		t.Fatal("worker RunConfig must inherit parent BeforeToolCall/AfterToolCall hooks")
	}
	_ = cfg.Batch.BeforeToolCall(context.Background(), agentcore.AgentToolCall{})
	_ = cfg.Batch.AfterToolCall(context.Background(), agentcore.AgentToolCall{}, agentcore.AgentToolResult{}, false)
	if !beforeCalled || !afterCalled {
		t.Fatalf("inherited hook callbacks not wired to subagentRuntimeConfig closures")
	}
	if cfg.Cleanup == nil {
		t.Fatal("worker RunConfig must carry BashJob cleanup")
	}
	if cfg.ContextWindow != 100000 {
		t.Fatalf("worker ContextWindow override = %d", cfg.ContextWindow)
	}
	names := map[string]bool{}
	for _, tl := range cfg.Batch.Registry.List() {
		names[tl.Name()] = true
	}
	if names["swarm"] || names["task"] || names["swarm_board"] {
		t.Fatalf("worker tools must exclude task/swarm and honor denied swarm_board, got %v", names)
	}

	cfg2 := buildSwarmWorkerRunConfig(sub, dir, swarm.ResolvedLLM{}, candidateTools, ToolPolicy{}, baseTools)
	foundBoard := false
	for _, tl := range cfg2.Batch.Registry.List() {
		if tl.Name() == "swarm_board" {
			foundBoard = true
		}
	}
	if !foundBoard {
		t.Fatal("expected swarm_board allowed by default for workers")
	}
}

func TestSwarmWorkerHonorsSetToolsOverrideNames(t *testing.T) {
	dir := t.TempDir()
	// Simulate SDK Session.SetTools narrowing session tools to read only.
	sub := &subagentRuntimeConfig{
		workingDir:      dir,
		contextWindow:   64000,
		compaction:      compaction.DefaultCompactionSettings,
		hasToolOverride: true,
		overrideTools:   []agentcore.AgentTool{&agenttool.ReadTool{}},
	}
	mgr := swarm.NewManager(swarm.ManagerConfig{RepoRoot: dir})
	defer mgr.Close()

	baseTools := ChildToolSet(dir, ToolPolicy{})
	// Candidate tools rebuilt from workDir builtins WOULD contain bash/write;
	// override filter must still restrict worker to the SetTools names (read).
	candidateTools := append(append([]agentcore.AgentTool(nil), baseTools...),
		mgr.Tool(), mgr.CoordinatorBoardTool())
	allowed := swarmWorkerAllowedTools(sub, candidateTools, ToolPolicy{})
	if len(allowed) != 1 || allowed[0].Name() != "read" {
		var names []string
		for _, tl := range allowed {
			names = append(names, tl.Name())
		}
		t.Fatalf("expected SetTools override to restrict worker to [read], got %v", names)
	}

	// buildSwarmWorkerRunConfig registry must contain exactly the same names.
	cfg := buildSwarmWorkerRunConfig(sub, dir, swarm.ResolvedLLM{}, candidateTools, ToolPolicy{}, baseTools)
	regNames := map[string]bool{}
	for _, tl := range cfg.Batch.Registry.List() {
		regNames[tl.Name()] = true
	}
	if len(regNames) != 1 || !regNames["read"] || regNames["bash"] || regNames["write"] {
		t.Fatalf("worker registry must match SetTools override names, got %v", regNames)
	}

	// When SetTools includes swarm_board explicitly, worker BoardTool survives.
	sub.overrideTools = append(sub.overrideTools, mgr.CoordinatorBoardTool())
	allowed2 := swarmWorkerAllowedTools(sub, candidateTools, ToolPolicy{})
	hasBoard := false
	for _, tl := range allowed2 {
		if tl.Name() == "swarm_board" {
			hasBoard = true
		}
	}
	if !hasBoard {
		t.Fatal("swarm_board present in SetTools override should be allowed for worker")
	}
}

func TestSetupEnvSwarmWorkerHonorsSetSubagentToolsEndToEnd(t *testing.T) {
	home := t.TempDir()
	t.Setenv("SPARROW_HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg"))
	repo := t.TempDir()
	if err := os.WriteFile(filepath.Join(repo, "go.mod"), []byte("module example.com/swtest\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := pubconfig.Config{}
	env, err := SetupEnvWithDisabledPluginsAndConfig("fake-model", "", "", "openai", "k", false, true, "", nil, false, ToolPolicy{}, repo, nil, &cfg)
	if err != nil {
		t.Fatalf("SetupEnv: %v", err)
	}
	defer env.CloseSwarm(nil)
	if env.Swarm == nil || env.Resolver == nil {
		t.Fatal("expected swarm and resolver wired")
	}

	// Narrow subagent tools to read-only (SDK Session.SetTools path).
	env.SetSubagentTools([]agentcore.AgentTool{&agenttool.ReadTool{}})

	var gotToolNames []string
	env.Resolver.SetStreamOverrideForTest(func(res swarm.ResolvedLLM) provider.StreamFn {
		return func(ctx context.Context, model string, llm provider.LlmContext, scfg provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
			gotToolNames = gotToolNames[:0]
			for _, tl := range llm.Tools {
				gotToolNames = append(gotToolNames, tl.Name())
			}
			msg := agentcore.AssistantMessage{
				RoleField:  agentcore.RoleAssistant,
				Content:    agentcore.ContentList{agentcore.NewTextContent("done")},
				StopReason: agentcore.StopReasonEndTurn,
			}
			s := provider.NewAssistantMessageEventStream(2)
			go func() {
				defer s.Close()
				s.TryEmit(provider.StreamDoneEvent{Message: msg})
				s.SetResult(msg)
			}()
			return s, nil
		}
	})

	res, err := env.Swarm.Add(context.Background(), "c1", swarm.AddRequest{Name: "w1", Brief: "inspect", Model: "fake-model"})
	if err != nil {
		t.Fatalf("swarm Add: %v", err)
	}
	if len(res) != 1 || res[0].State != swarm.WorkerWaiting {
		t.Fatalf("worker did not finish cleanly: %+v", res)
	}
	if len(gotToolNames) != 1 || gotToolNames[0] != "read" {
		t.Fatalf("worker received tools %v, want only [read] after SetSubagentTools narrowing", gotToolNames)
	}
}

func TestSetupEnvRegistersSwarmBeforePolicyAndEnvCloseSwarm(t *testing.T) {
	home := t.TempDir()
	t.Setenv("SPARROW_HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg"))
	repo := t.TempDir()
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := pubconfig.Config{}
	env, err := SetupEnvWithDisabledPluginsAndConfig("fake-model", "", "", "openai", "k", false, true, "", nil, false, NewToolPolicy(nil, []string{"swarm"}), repo, nil, &cfg)
	if err != nil {
		t.Fatalf("SetupEnv with disallowed swarm: %v", err)
	}
	defer env.CloseSwarm(nil)
	if SwarmFromTools(env.Tools) != nil {
		t.Fatal("disallowed swarm must not appear in env.Tools")
	}
	if SwarmFromTools(env.AllTools) != nil {
		t.Fatal("closed swarm tool must be removed from AllTools when swarm is disallowed")
	}
	if env.Swarm != nil {
		t.Fatal("Env.Swarm must be nil when swarm is explicitly disallowed")
	}

	cfg2 := pubconfig.Config{}
	env2, err := SetupEnvWithDisabledPluginsAndConfig("fake-model", "", "", "openai", "k", false, true, "", nil, false, NewToolPolicy(nil, []string{"swarm_board"}), repo, nil, &cfg2)
	if err != nil {
		t.Fatalf("SetupEnv with disallowed swarm_board: %v", err)
	}
	defer env2.CloseSwarm(nil)
	if SwarmFromTools(env2.Tools) == nil {
		t.Fatal("swarm must remain when only swarm_board disallowed")
	}
	for _, tool := range env2.Tools {
		if tool.Name() == "swarm_board" {
			t.Fatal("swarm_board must be removed from coordinator env.Tools when disallowed")
		}
	}

	env3, err := SetupEnvWithDisabledPluginsAndConfig("fake-model", "", "", "openai", "k", true, true, "", nil, false, ToolPolicy{}, repo, nil, &pubconfig.Config{})
	if err != nil {
		t.Fatalf("SetupEnv --no-tools: %v", err)
	}
	if env3.Swarm != nil || SwarmFromTools(env3.Tools) != nil {
		t.Fatal("--no-tools must not wire swarm")
	}
}
