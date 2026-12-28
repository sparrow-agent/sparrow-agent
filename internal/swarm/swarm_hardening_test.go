package swarm

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pubconfig "github.com/sparrow-agent/sparrow-agent/config"
	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
	"github.com/sparrow-agent/sparrow-agent/internal/runtime"
)

func streamWithUsage(text string, inTok, outTok int, cost float64) provider.StreamFn {
	return func(ctx context.Context, model string, _ provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		s := provider.NewAssistantMessageEventStream(4)
		msg := agentcore.AssistantMessage{
			RoleField:  agentcore.RoleAssistant,
			Model:      model,
			Content:    agentcore.ContentList{agentcore.NewTextContent(text)},
			StopReason: agentcore.StopReasonEndTurn,
		}
		if inTok > 0 || outTok > 0 || cost > 0 {
			msg.Usage = &agentcore.Usage{InputTokens: inTok, OutputTokens: outTok, EstimatedCostUSD: cost}
		}
		go func() {
			defer s.Close()
			s.TryEmit(provider.StreamStartEvent{Partial: msg})
			s.TryEmit(provider.StreamDoneEvent{Message: msg})
			s.SetResult(msg)
		}()
		return s, nil
	}
}

func TestSwarmWorkerBoardToolPolicyFilterAndRealUsage(t *testing.T) {
	resolver := NewLLMResolver(func() ParentLLM {
		return ParentLLM{Model: "parent-model", ProviderName: "anthropic"}
	}, pubconfig.Config{}, func(string) string { return "" })
	resolver.SetStreamOverrideForTest(func(r ResolvedLLM) provider.StreamFn {
		return func(ctx context.Context, model string, llm provider.LlmContext, cfg provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
			sawBoard := false
			for _, tl := range llm.Tools {
				switch tl.Name() {
				case "swarm_board":
					sawBoard = true
				case "task", "swarm":
					t.Errorf("worker received forbidden tool %q", tl.Name())
				}
			}
			if sawBoard {
				t.Errorf("worker received BoardTool despite policy filter removing it")
			}
			if strings.Contains(llm.SystemPrompt, "swarm_board") {
				t.Errorf("worker system prompt mentions swarm_board even though tool was filtered out: %q", llm.SystemPrompt)
			}
			return streamWithUsage("real usage reply", 100, 50, 0.02)(ctx, model, llm, cfg)
		}
	})
	var usageReports []runtime.SubAgentUsage
	var usageMu sync.Mutex
	mgr := NewManager(ManagerConfig{
		RepoRoot:   t.TempDir(),
		Resolver:   resolver,
		ToolFilter: func(ts []agentcore.AgentTool) []agentcore.AgentTool { return applyBoardDropForTest(ts) },
		ChildTools: func(workDir string) []agentcore.AgentTool {
			return []agentcore.AgentTool{&agenttool.ReadTool{}}
		},
		OnUsage: func(_ context.Context, _, _ string, u runtime.SubAgentUsage, _ error) {
			usageMu.Lock()
			usageReports = append(usageReports, u)
			usageMu.Unlock()
		},
	})
	defer mgr.Close()

	res, err := mgr.Add(context.Background(), "c1", AddRequest{Name: "w1", Brief: "go", Model: "model-a"})
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	if len(res) != 1 || res[0].Tokens != 150 || fmt.Sprintf("%.2f", res[0].CostUSD) != "0.02" {
		t.Fatalf("expected real usage tokens=150 cost=0.02, got %+v", res)
	}
	snaps := mgr.Status()
	if len(snaps) != 1 || snaps[0].Tokens != 150 {
		t.Fatalf("Status should reflect real tokens, got %+v", snaps)
	}
	usageMu.Lock()
	defer usageMu.Unlock()
	if len(usageReports) != 1 || usageReports[0].InputTokens != 100 || usageReports[0].OutputTokens != 50 {
		t.Fatalf("expected OnUsage reported once with real usage, got %+v", usageReports)
	}
	if usageReports[0].Provider == "" || usageReports[0].Model != "model-a" {
		t.Fatalf("expected OnUsage Provider and Model populated, got %+v", usageReports[0])
	}
}

func applyBoardDropForTest(ts []agentcore.AgentTool) []agentcore.AgentTool {
	var out []agentcore.AgentTool
	for _, t := range ts {
		if t.Name() != "swarm_board" {
			out = append(out, t)
		}
	}
	return out
}

func TestSwarmTokenAndCostBudgetStopAndBlockNewWork(t *testing.T) {
	for _, tc := range []struct {
		name      string
		maxTokens int64
		maxCost   float64
	}{
		{"token-budget", 120, 0},
		// maxCost 0.0005 USD: with default fallback rates ($3/$15 per MTok),
		// 100 input + 50 output tokens = $0.00105 > $0.0005 budget — and stream
		// reports ONLY tokens (EstimatedCostUSD = 0), matching real providers.
		{"cost-budget-token-only-usage", 0, 0.0005},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolver := NewLLMResolver(func() ParentLLM {
				return ParentLLM{Model: "parent", ProviderName: "anthropic"}
			}, pubconfig.Config{}, func(string) string { return "" })
			resolver.SetStreamOverrideForTest(func(ResolvedLLM) provider.StreamFn {
				return streamWithUsage("consumed budget", 100, 50, 0)
			})
			mgr := NewManager(ManagerConfig{
				RepoRoot:   t.TempDir(),
				Resolver:   resolver,
				MaxTokens:  tc.maxTokens,
				MaxCostUSD: tc.maxCost,
			})
			defer mgr.Close()

			res, err := mgr.Add(context.Background(), "c1", AddRequest{Name: "spender", Brief: "burn", Model: "model-a"})
			if err != nil {
				t.Fatalf("first Add should spawn worker (budget consumed during run): %v", err)
			}
			if res[0].State != WorkerBudgetLimited {
				t.Fatalf("worker state = %s, want budget_limited (err=%s)", res[0].State, res[0].Error)
			}
			if _, err := mgr.Add(context.Background(), "c2", AddRequest{Name: "another", Brief: "more", Model: "model-a"}); err == nil || !strings.Contains(err.Error(), "budget exhausted") {
				t.Fatalf("new Add after budget exhausted must fail with budget error, got %v", err)
			}
			if _, err := mgr.Send(context.Background(), "c3", "spender", "continue", true); err == nil || !strings.Contains(err.Error(), "budget exhausted") {
				t.Fatalf("Send after budget exhausted must fail with budget error, got %v", err)
			}
		})
	}
}

func TestSwarmSemaphoreHardConcurrencyCap(t *testing.T) {
	resolver := NewLLMResolver(func() ParentLLM {
		return ParentLLM{Model: "parent", ProviderName: "anthropic"}
	}, pubconfig.Config{}, func(string) string { return "" })
	var active, peak atomic.Int32
	gate := make(chan struct{})
	resolver.SetStreamOverrideForTest(func(ResolvedLLM) provider.StreamFn {
		return func(ctx context.Context, model string, llm provider.LlmContext, cfg provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
			cur := active.Add(1)
			for {
				p := peak.Load()
				if cur <= p || peak.CompareAndSwap(p, cur) {
					break
				}
			}
			select {
			case <-gate:
			case <-ctx.Done():
			}
			active.Add(-1)
			return streamWithUsage("ok", 0, 0, 0)(ctx, model, llm, cfg)
		}
	})
	mgr := NewManager(ManagerConfig{
		RepoRoot: t.TempDir(),
		Resolver: resolver,
		Sem:      make(chan struct{}, 1),
	})
	defer mgr.Close()

	waitFalse := false
	if _, err := mgr.Add(context.Background(), "c1", AddRequest{Name: "c", Brief: "work", Model: "model-a", N: 3, Wait: &waitFalse}); err != nil {
		t.Fatalf("Add: %v", err)
	}
	// Give all three goroutines time to contend on the semaphore; peak must stay 1.
	time.Sleep(150 * time.Millisecond)
	close(gate)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := mgr.Wait(ctx, "all"); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if got := peak.Load(); got != 1 {
		t.Fatalf("peak concurrent workers = %d, want hard cap 1", got)
	}
}

func TestSwarmWorktreeUsesBaselineWithUncommittedAndPreservesOnClose(t *testing.T) {
	repo := initTestRepo(t)
	// Uncommitted tracked edit + untracked file before worker spawn.
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("hello user dirty edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "user-draft.txt"), []byte("untracked draft"), 0o644); err != nil {
		t.Fatal(err)
	}

	resolver := NewLLMResolver(func() ParentLLM {
		return ParentLLM{Model: "parent", ProviderName: "anthropic"}
	}, pubconfig.Config{}, func(string) string { return "" })
	resolver.SetStreamOverrideForTest(func(ResolvedLLM) provider.StreamFn {
		return streamWithUsage("ok", 0, 0, 0)
	})
	mgr := NewManager(ManagerConfig{RepoRoot: repo, Resolver: resolver})
	t.Cleanup(func() { mgr.Close() })

	res, err := mgr.Add(context.Background(), "c1", AddRequest{Name: "wtd", Brief: "inspect", Workspace: "worktree"})
	if err != nil {
		t.Fatalf("Add worktree: %v", err)
	}
	wdir := res[0].WorkDir
	if !strings.HasPrefix(res[0].Branch, "sparrow-swarm/") {
		t.Fatalf("expected sparrow-swarm/ branch prefix, got %q", res[0].Branch)
	}
	b, err := os.ReadFile(filepath.Join(wdir, "README.md"))
	if err != nil || string(b) != "hello user dirty edit\n" {
		t.Fatalf("worker worktree missing user's uncommitted README state: %q err=%v", b, err)
	}
	if _, err := os.Stat(filepath.Join(wdir, "user-draft.txt")); err != nil {
		t.Fatalf("worker worktree missing untracked baseline file: %v", err)
	}
	// Baseline dirty overlay makes worktree dirty relative to HEAD commit;
	// original repo must remain untouched by worker changes.
	if err := os.WriteFile(filepath.Join(wdir, "README.md"), []byte("worker edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	origB, _ := os.ReadFile(filepath.Join(repo, "README.md"))
	if string(origB) != "hello user dirty edit\n" {
		t.Fatalf("worker edit leaked to original repo: %q", origB)
	}

	// Reset (session switch) preserves dirty worktree non-destructively and clears roster/board.
	mgr.Reset()
	if len(mgr.Status()) != 0 || len(mgr.Board(0)) != 0 {
		t.Fatalf("Reset did not clear roster/board: %+v", mgr.Status())
	}
	if _, err := os.Stat(filepath.Join(wdir, "README.md")); err != nil {
		t.Fatalf("dirty worktree file must be preserved after Reset, got %v", err)
	}
	mgr.Close()
	notes := strings.Join(mgr.CloseNotes(), "\n")
	if !strings.Contains(notes, wdir) || !strings.Contains(notes, res[0].Branch) {
		t.Fatalf("CloseNotes should report retained worktree and branch path, got %q", notes)
	}
	// Test cleanup removes the retained worktree we deliberately kept.
	cleanupRepoWorktree(t, repo, wdir, res[0].Branch)
}

func TestSwarmBackgroundBashCleanupCalledBeforeDone(t *testing.T) {
	// Verify Manager invokes RunConfig.Cleanup on worker turn completion.
	cleanupCalled := make(chan struct{}, 1)
	resolver := NewLLMResolver(func() ParentLLM {
		return ParentLLM{Model: "parent", ProviderName: "anthropic"}
	}, pubconfig.Config{}, func(string) string { return "" })
	resolver.SetStreamOverrideForTest(func(ResolvedLLM) provider.StreamFn {
		return streamWithUsage("finished", 0, 0, 0)
	})
	mgr := NewManager(ManagerConfig{
		RepoRoot: t.TempDir(),
		Resolver: resolver,
		BuildRunConfig: func(workDir string, llm ResolvedLLM, tools []agentcore.AgentTool) runtime.RunConfig {
			cfg := defaultWorkerRunConfig(llm, tools)
			cfg.Cleanup = func() { cleanupCalled <- struct{}{} }
			return cfg
		},
	})
	defer mgr.Close()

	res, err := mgr.Add(context.Background(), "c1", AddRequest{Name: "cu", Brief: "go", Model: "model-a"})
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	// Add(wait=true) returns after doneCh closes, which happens after Cleanup ran.
	_ = res
	select {
	case <-cleanupCalled:
	case <-time.After(time.Second):
		t.Fatal("RunConfig.Cleanup was not called before worker turn completion")
	}
}

func TestSwarmFanOutLimitAndCatalogNoSecrets(t *testing.T) {
	dir := t.TempDir()
	resolver := NewLLMResolver(func() ParentLLM {
		return ParentLLM{Model: "parent-model", ProviderName: "anthropic"}
	}, pubconfig.Config{
		Connections: map[string]pubconfig.Connection{
			"east": {Provider: "openai", BaseURL: "https://gateway.example.com/v1", Credential: "my-secret-cred", Model: "gpt-test"},
		},
		Swarm: pubconfig.SwarmSettings{Models: map[string]string{"fast": "east:gpt-test"}},
	}, func(string) string { return "ambient-secret-value" })
	resolver.SetStreamOverrideForTest(func(ResolvedLLM) provider.StreamFn {
		return streamWithUsage("ok", 0, 0, 0)
	})
	mgr := NewManager(ManagerConfig{RepoRoot: dir, Resolver: resolver})
	defer mgr.Close()

	for _, n := range []int{50, 1_000_000_000, -1} {
		_, err := mgr.Add(context.Background(), "c1", AddRequest{Name: "big", Brief: "x", N: n})
		if err == nil || !strings.Contains(err.Error(), "exceeds maximum") && !strings.Contains(err.Error(), "must be positive") {
			t.Fatalf("expected pre-expansion fan-out cap error for n=%d, got %v", n, err)
		}
	}
	cat := mgr.Resolver().FormatCatalog("")
	for _, secret := range []string{"ambient-secret-value"} {
		if strings.Contains(cat, secret) {
			t.Fatalf("catalog leaked secret %q: %s", secret, cat)
		}
	}
	if !strings.Contains(cat, "fast") || !strings.Contains(cat, "east") {
		t.Fatalf("catalog missing alias/connection info: %s", cat)
	}
}

func cleanupRepoWorktree(t *testing.T, repo, dir, branch string) {
	t.Helper()
	_ = RemoveWorktree(context.Background(), repo, dir, branch, true)
}

func TestSwarmCostEstimateUsesEntryPricesAndInspectWorktreeFailsClosed(t *testing.T) {
	u := agentcore.Usage{InputTokens: 1_000_000, OutputTokens: 1_000_000}
	if got := additionalUsageCostUSD(u, &pubconfig.ModelEntry{InputPricePerMillion: 2, OutputPricePerMillion: 10}, false); got != 12 {
		t.Fatalf("custom entry price estimate = %v, want 12", got)
	}
	// Provider-reported EstimatedCostUSD is handled by SubAgentUsage.Add itself
	// (additional delta must be 0 to avoid double counting).
	u.EstimatedCostUSD = 0.42
	if got := additionalUsageCostUSD(u, nil, false); got != 0 {
		t.Fatalf("additional cost delta when provider reported cost = %v, want 0", got)
	}
	// Cache token accounting differs by protocol: OpenAI prompt_tokens already
	// include cached tokens (no double add); Anthropic input_tokens exclude them.
	uc := agentcore.Usage{InputTokens: 100, CacheReadTokens: 900}
	openAICost := additionalUsageCostUSD(uc, &pubconfig.ModelEntry{InputPricePerMillion: 1}, false)
	anthCost := additionalUsageCostUSD(uc, &pubconfig.ModelEntry{InputPricePerMillion: 1}, true)
	if openAICost != 0.0001 || anthCost != 0.001 {
		t.Fatalf("cache cost protocol mismatch: openai=%v (want 0.0001) anthropic=%v (want 0.001)", openAICost, anthCost)
	}

	// rev-list failure (nonexistent base commit SHA) must report dirty=true so
	// cleanup never branch -D's a branch with potentially valuable commits.
	repo := initTestRepo(t)
	// Spawn worker in worktree, then point its recorded baseSHA at a nonexistent
	// commit so rev-list fails during cleanup inspection.
	resolver2 := NewLLMResolver(func() ParentLLM {
		return ParentLLM{Model: "parent", ProviderName: "anthropic"}
	}, pubconfig.Config{}, func(string) string { return "" })
	resolver2.SetStreamOverrideForTest(func(ResolvedLLM) provider.StreamFn { return fakeTextStream("done") })
	mgr2 := NewManager(ManagerConfig{RepoRoot: repo, Resolver: resolver2})
	defer mgr2.Close()
	res, err := mgr2.Add(context.Background(), "c1", AddRequest{Name: "revw", Brief: "x", Workspace: "worktree"})
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	wdir, wbranch := res[0].WorkDir, res[0].Branch
	mgr2.mu.Lock()
	mgr2.workers["revw"].baseSHA = "ffffffffffffffffffffffffffffffffffffffff"
	mgr2.mu.Unlock()

	notes, err := mgr2.Kill("revw")
	if err != nil {
		t.Fatalf("Kill: %v", err)
	}
	if len(notes) != 1 || !strings.Contains(notes[0], "kept") {
		t.Fatalf("rev-list failure must keep worktree/branch, got notes=%v", notes)
	}
	if _, err := os.Stat(wdir); err != nil {
		t.Fatalf("worktree must still exist after failed rev-list, got %v", err)
	}
	// Branch must not have been deleted.
	gitCheck := exec.Command("git", "show-ref", "--verify", "--quiet", "refs/heads/"+wbranch)
	gitCheck.Dir = repo
	if err := gitCheck.Run(); err != nil {
		t.Fatalf("branch %s was deleted despite rev-list failure", wbranch)
	}
	cleanupRepoWorktree(t, repo, wdir, wbranch)
}

func TestSwarmWorktreeUnmodifiedWorkerRemovedDespiteDirtyBaseline(t *testing.T) {
	repo := initTestRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("user dirty baseline\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	resolver := NewLLMResolver(func() ParentLLM {
		return ParentLLM{Model: "parent", ProviderName: "anthropic"}
	}, pubconfig.Config{}, func(string) string { return "" })
	resolver.SetStreamOverrideForTest(func(ResolvedLLM) provider.StreamFn {
		return fakeTextStream("done without edits")
	})
	mgr := NewManager(ManagerConfig{RepoRoot: repo, Resolver: resolver})
	defer mgr.Close()

	res, err := mgr.Add(context.Background(), "c1", AddRequest{Name: "noop", Brief: "read only", Workspace: "worktree"})
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	wdir, branch := res[0].WorkDir, res[0].Branch
	// Worker made no file edits or commits despite baseline overlay being dirty.
	notes, err := mgr.Kill("noop")
	if err != nil {
		t.Fatalf("Kill: %v", err)
	}
	if len(notes) != 1 || strings.Contains(notes[0], "kept") {
		t.Fatalf("unmodified worker must NOT be reported as kept dirty worktree, got %v", notes)
	}
	if _, err := os.Stat(wdir); !os.IsNotExist(err) {
		t.Fatalf("unmodified worker worktree dir should be removed, stat err=%v", err)
	}
	gitCheck := exec.Command("git", "show-ref", "--verify", "--quiet", "refs/heads/"+branch)
	gitCheck.Dir = repo
	if err := gitCheck.Run(); err == nil {
		t.Fatalf("unmodified worker branch %s should be deleted", branch)
	}
	mgr.Close()
	if len(mgr.CloseNotes()) != 0 {
		t.Fatalf("no retained notes expected, got %v", mgr.CloseNotes())
	}
	// Original user dirty file untouched.
	b, _ := os.ReadFile(filepath.Join(repo, "README.md"))
	if string(b) != "user dirty baseline\n" {
		t.Fatalf("original repo file altered: %q", b)
	}
}
