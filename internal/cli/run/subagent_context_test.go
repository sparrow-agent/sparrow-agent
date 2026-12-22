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
	"github.com/sparrow-agent/sparrow-agent/internal/compaction"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
)

func TestSetupEnvAndSetSubagentContextConcurrency(t *testing.T) {
	t.Setenv("KIMI_API_KEY", "test-key")
	t.Setenv("SPARROW_HOME", t.TempDir())

	env, err := SetupEnv("k3.1-pro", "", "", "kimi-coding", "", false, true, "", nil, false, ToolPolicy{}, t.TempDir())
	if err != nil {
		t.Fatalf("SetupEnv: %v", err)
	}
	if env.subagentCtx == nil {
		t.Fatal("subagentCtx should be initialized")
	}
	if env.subagentCtx.contextWindow != 256_000 {
		t.Errorf("initial subagent contextWindow = %d, want 256000", env.subagentCtx.contextWindow)
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func(n int) {
			defer wg.Done()
			settings := compaction.DefaultCompactionSettings
			settings.MaxContext = 100_000 + n
			env.SetSubagentContext(1_000_000, settings)
		}(i)
		go func() {
			defer wg.Done()
			_ = env.subagentCtx.buildRunConfig(env.Cwd, ToolPolicy{})
		}()
	}
	wg.Wait()

	rc := env.subagentCtx.buildRunConfig(env.Cwd, ToolPolicy{})
	if rc.ContextWindow != 1_000_000 || rc.Compaction.MaxContext < 100_000 {
		t.Errorf("after concurrent updates: contextWindow=%d maxContext=%d", rc.ContextWindow, rc.Compaction.MaxContext)
	}
}

func TestSetSubagentRuntimeUpdatesModelProviderCredentialsAndWindow(t *testing.T) {
	t.Setenv("KIMI_API_KEY", "test-key")
	t.Setenv("SPARROW_HOME", t.TempDir())

	env, err := SetupEnv("k3.1-pro", "", "", "kimi-coding", "", false, true, "", nil, false, ToolPolicy{}, t.TempDir())
	if err != nil {
		t.Fatalf("SetupEnv: %v", err)
	}

	newCreds := provider.NewCredentialStore(nil)
	newCreds.SetActiveOverride("google", "sk-google-switched", "config")
	newProv, _, err := provider.ResolveProvider("gemini-4-neon", "", "", "google", func(string) string { return "sk-google-switched" })
	if err != nil {
		t.Fatalf("ResolveProvider: %v", err)
	}
	newSettings := compaction.DefaultCompactionSettings
	newSettings.MaxContext = 400_000

	env.SetSubagentRuntime("gemini-4-neon", "google", newProv, newCreds, 1_000_000, newSettings)

	rc := env.subagentCtx.buildRunConfig(env.Cwd, ToolPolicy{})
	if rc.Model != "gemini-4-neon" || rc.Provider != "google" {
		t.Fatalf("subagent model/provider = (%q, %q), want (gemini-4-neon, google)", rc.Model, rc.Provider)
	}
	if rc.ContextWindow != 1_000_000 || rc.Compaction.MaxContext != 400_000 {
		t.Fatalf("subagent window/maxContext = (%d, %d), want (1000000, 400000)", rc.ContextWindow, rc.Compaction.MaxContext)
	}
	if got := rc.GetAPIKey(context.Background(), "google"); got != "sk-google-switched" {
		t.Fatalf("subagent GetAPIKey = %q, want sk-google-switched", got)
	}
}

func TestSubagentInheritsDynamicReadRoots(t *testing.T) {
	t.Setenv("KIMI_API_KEY", "test-key")
	t.Setenv("SPARROW_HOME", t.TempDir())

	workDir := t.TempDir()
	extDir := t.TempDir()
	extFile := filepath.Join(extDir, "allowed.txt")
	siblingFile := filepath.Join(extDir, "sibling.txt")
	if err := os.WriteFile(extFile, []byte("external content"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(siblingFile, []byte("sibling secret"), 0o644); err != nil {
		t.Fatal(err)
	}

	env, err := SetupEnv("k3.1-pro", "", "", "kimi-coding", "", false, true, "", nil, false, ToolPolicy{}, workDir)
	if err != nil {
		t.Fatalf("SetupEnv: %v", err)
	}

	execTool := func(reg *agenttool.ToolRegistry, name string, args map[string]any) string {
		t.Helper()
		tool, ok := reg.Get(name)
		if !ok {
			t.Fatalf("tool %q not registered", name)
		}
		raw, err := json.Marshal(args)
		if err != nil {
			t.Fatalf("marshal args: %v", err)
		}
		res, gerr := tool.Execute(context.Background(), "c1", raw, nil)
		if gerr != nil {
			t.Fatalf("%s.Execute: %v", name, gerr)
		}
		return agentcore.ContentToText(res.Content)
	}

	// Before AllowReadRoots, child read tool blocks the external file.
	beforeRC := env.subagentCtx.buildRunConfig(env.Cwd, ToolPolicy{})
	if got := execTool(beforeRC.Batch.Registry, "read", map[string]any{"path": extFile}); !strings.Contains(got, "outside the workspace root") {
		t.Fatalf("child read before AllowReadRoots = %q, want boundary error", got)
	}

	// Grant dynamic read root on parent tools.
	agenttool.AllowReadRoots(env.Tools, extFile)

	// Child read tool now reads extFile, still blocks siblingFile, and child write still blocks extFile.
	afterRC := env.subagentCtx.buildRunConfig(env.Cwd, ToolPolicy{})
	if got := execTool(afterRC.Batch.Registry, "read", map[string]any{"path": extFile}); !strings.Contains(got, "external content") {
		t.Fatalf("child read after AllowReadRoots = %q, want external content", got)
	}
	if got := execTool(afterRC.Batch.Registry, "read", map[string]any{"path": siblingFile}); !strings.Contains(got, "outside the workspace root") {
		t.Fatalf("child read sibling = %q, want boundary error", got)
	}
	if got := execTool(afterRC.Batch.Registry, "write", map[string]any{"path": extFile, "content": "hacked"}); !strings.Contains(got, "outside the workspace root") {
		t.Fatalf("child write = %q, want boundary error", got)
	}
}
