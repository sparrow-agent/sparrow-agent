package run

import (
	"sync"
	"testing"

	"github.com/sparrow-agent/sparrow-agent/internal/compaction"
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
			env.subagentCtx.mu.RLock()
			_ = env.subagentCtx.contextWindow
			_ = env.subagentCtx.compaction
			env.subagentCtx.mu.RUnlock()
		}()
	}
	wg.Wait()

	env.subagentCtx.mu.RLock()
	cw := env.subagentCtx.contextWindow
	mc := env.subagentCtx.compaction.MaxContext
	env.subagentCtx.mu.RUnlock()
	if cw != 1_000_000 || mc < 100_000 {
		t.Errorf("after concurrent updates: contextWindow=%d maxContext=%d", cw, mc)
	}
}
