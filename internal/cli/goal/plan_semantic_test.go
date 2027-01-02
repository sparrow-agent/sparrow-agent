package goal

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
	"github.com/sparrow-agent/sparrow-agent/internal/runtime"
)

type fakeSemRO struct{ name string }

func (f fakeSemRO) Name() string        { return f.name }
func (f fakeSemRO) Description() string { return "fake read-only semantic" }
func (f fakeSemRO) Schema() json.RawMessage {
	return json.RawMessage(`{"type":"object"}`)
}
func (f fakeSemRO) ExecutionMode() agentcore.ToolExecutionMode {
	return agentcore.ToolExecutionParallel
}
func (f fakeSemRO) Execute(context.Context, string, json.RawMessage, agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
	return agentcore.AgentToolResult{}, nil
}
func (f fakeSemRO) ReadOnlySemantic() bool { return true }

type fakeSemWrite struct{ fakeSemRO }

func (f fakeSemWrite) ReadOnlySemantic() bool { return false }

func TestPlanModeAllowsOnlyMarkedSemanticReadOnlyTools(t *testing.T) {
	base := agenttool.NewToolRegistry()
	for _, tl := range []agentcore.AgentTool{
		fakeSemRO{"repo_map"},
		fakeSemWrite{fakeSemRO{"semantic_edit"}},
		&agenttool.WriteTool{},
	} {
		_ = base.Register(tl)
	}
	m := Mode{Plan: true}
	cfg := runtime.RunConfig{Batch: agenttool.BatchConfig{ToolExecutorConfig: agenttool.ToolExecutorConfig{Registry: base}}}
	ac := &agentcore.AgentContext{}
	m.Configure(&cfg, ac)
	got := map[string]bool{}
	for _, tl := range ac.Tools {
		got[tl.Name()] = true
	}
	if !got["repo_map"] || !got["submit_plan"] || got["semantic_edit"] || got["write"] {
		t.Fatalf("Plan Configure tool set = %v, want only marked read-only semantic + submit_plan", got)
	}
}

func TestPlanModeBashOnlyUsesFallbackReadOnlyTools(t *testing.T) {
	base := agenttool.NewToolRegistry()
	bashTool := &agenttool.BashTool{}
	_ = base.Register(bashTool)

	fallback := []agentcore.AgentTool{
		&agenttool.ReadTool{Root: t.TempDir()},
		&agenttool.GrepTool{Root: t.TempDir()},
		&agenttool.FindTool{Root: t.TempDir()},
	}
	m := Mode{Plan: true}
	cfg := runtime.RunConfig{Batch: agenttool.BatchConfig{ToolExecutorConfig: agenttool.ToolExecutorConfig{Registry: base}}}
	origTools := []agentcore.AgentTool{bashTool}
	ac := &agentcore.AgentContext{Tools: origTools}
	m.ConfigureWithPlanFallback(&cfg, ac, func() []agentcore.AgentTool { return fallback })

	got := map[string]bool{}
	for _, tl := range ac.Tools {
		got[tl.Name()] = true
	}
	if !got["read"] || !got["grep"] || !got["find"] || got["bash"] {
		t.Fatalf("bash-only Plan fallback tools = %v, want read/grep/find without bash", got)
	}
	m.Finish()
	if len(ac.Tools) != 1 || ac.Tools[0].Name() != "bash" {
		t.Fatalf("Finish() did not restore original tools: %v", ac.Tools)
	}

	// Empty base (--no-tools) must stay empty even with a fallback provider.
	emptyBase := agenttool.NewToolRegistry()
	cfgEmpty := runtime.RunConfig{Batch: agenttool.BatchConfig{ToolExecutorConfig: agenttool.ToolExecutorConfig{Registry: emptyBase}}}
	acEmpty := &agentcore.AgentContext{}
	called := false
	mEmpty := Mode{Plan: true}
	mEmpty.ConfigureWithPlanFallback(&cfgEmpty, acEmpty, func() []agentcore.AgentTool {
		called = true
		return fallback
	})
	if called || len(acEmpty.Tools) != 0 {
		t.Fatalf("--no-tools Plan Mode must not invoke fallback, called=%v tools=%v", called, acEmpty.Tools)
	}
}
