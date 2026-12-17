package run

import (
	"context"
	"sync"
	"testing"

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
