package run

import (
	"testing"

	pubconfig "github.com/sparrow-agent/sparrow-agent/config"
	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/trust"
)

func hasTool(tools []agentcore.AgentTool, name string) bool {
	for _, tl := range tools {
		if tl.Name() == name {
			return true
		}
	}
	return false
}

func TestSetupEnvSemanticOptInAndToolPolicy(t *testing.T) {
	cwd := t.TempDir()
	mk := func(t *testing.T, policy ToolPolicy, enabled *bool) Env {
		t.Helper()
		cfg := pubconfig.Config{Semantic: pubconfig.SemanticConfig{Enabled: enabled}}
		env, err := SetupEnvWithDisabledPluginsAndConfig("gpt-4o", "", "", "openai", "k", false, true, "", nil, false, policy, cwd, nil, &cfg)
		if err != nil {
			t.Fatalf("SetupEnv: %v", err)
		}
		t.Cleanup(func() {
			env.CloseSemantic()
			if env.BashJobs != nil {
				env.BashJobs.KillAll()
			}
		})
		return env
	}

	// Default off: no semantic tools, nil manager.
	e0 := mk(t, NewToolPolicy(nil, nil), nil)
	if e0.Semantic != nil || hasTool(e0.Tools, "repo_map") || hasTool(e0.Tools, "semantic_edit") {
		t.Fatal("semantic tools registered when [semantic].enabled unset")
	}

	// Enabled: all 4 registered in active and AllTools, SideEffectTools gated.
	vTrue := true
	e1 := mk(t, NewToolPolicy(nil, nil), &vTrue)
	for _, name := range []string{"repo_map", "symbol_inspect", "blast_radius", "semantic_edit"} {
		if !hasTool(e1.Tools, name) || !hasTool(e1.AllTools, name) {
			t.Fatalf("enabled semantic tool %q missing from Tools/AllTools", name)
		}
	}
	if !trust.SideEffectTools["semantic_edit"] {
		t.Fatal("semantic_edit missing from trust.SideEffectTools")
	}

	// --disallowed-tools semantic_edit removes it from active tools but keeps in AllTools for SetTools.
	e2 := mk(t, NewToolPolicy(nil, []string{"semantic_edit"}), &vTrue)
	if hasTool(e2.Tools, "semantic_edit") || !hasTool(e2.Tools, "repo_map") || !hasTool(e2.AllTools, "semantic_edit") {
		t.Fatal("disallowed-tools did not filter semantic_edit cleanly")
	}

	// --allowed-tools semantic_edit validates and keeps semantic_edit only among semantic tools.
	e3 := mk(t, NewToolPolicy([]string{"semantic_edit"}, nil), &vTrue)
	if !hasTool(e3.Tools, "semantic_edit") || hasTool(e3.Tools, "repo_map") {
		t.Fatal("allowed-tools did not retain only semantic_edit")
	}
}
