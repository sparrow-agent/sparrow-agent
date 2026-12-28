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
	if !got["repo_map"] || got["semantic_edit"] || got["write"] {
		t.Fatalf("Plan Configure tool set = %v, want only marked read-only semantic + builtin reads", got)
	}
}
