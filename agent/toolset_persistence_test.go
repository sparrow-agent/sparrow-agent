package agent_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/sparrow-agent/sparrow-agent/agent"
	"github.com/sparrow-agent/sparrow-agent/session"
)

func sortedStrings(in []string) []string {
	out := append([]string(nil), in...)
	sort.Strings(out)
	return out
}

func assertToolSet(t *testing.T, label string, got, want []string) {
	t.Helper()
	g := sortedStrings(got)
	w := sortedStrings(want)
	if !slices.Equal(g, w) {
		t.Fatalf("%s ToolNames = %v, want %v", label, g, w)
	}
}

func TestResumeToolOptionCombinationsAndSubagentInheritance(t *testing.T) {
	hermetic(t)
	t.Setenv("OPENROUTER_API_KEY", "test-key")

	store := session.NewMemoryStore()
	sess, err := agent.New(
		agent.WithModel("openrouter/free"),
		agent.WithTools("read", "grep", "task"),
		agent.WithSessionStore(store),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	sessID := sess.ID()
	if err := sess.AppendUsage(agent.UsageRecord{Source: "test", InputTokens: 1}); err != nil {
		t.Fatalf("AppendUsage: %v", err)
	}
	leafWithAll := sess.LeafID()
	if err := sess.SetTools("read", "grep"); err != nil {
		t.Fatalf("SetTools(read,grep): %v", err)
	}
	_ = sess.Close()

	// 1. WithDisallowedTools alone narrows persisted [read, grep] to [read].
	rDeny, err := agent.Resume(context.Background(), store, sessID, agent.WithDisallowedTools("grep"))
	if err != nil {
		t.Fatalf("Resume(WithDisallowedTools): %v", err)
	}
	assertToolSet(t, "Resume(WithDisallowedTools)", rDeny.ToolNames(), []string{"read"})
	// SwitchLeaf back to branch with [read, grep, task] keeps grep excluded.
	if err := rDeny.SwitchLeaf(context.Background(), leafWithAll); err != nil {
		t.Fatalf("SwitchLeaf on denied session: %v", err)
	}
	assertToolSet(t, "SwitchLeaf after WithDisallowedTools", rDeny.ToolNames(), []string{"read", "task"})
	_ = rDeny.Close()

	// 2. WithCustomTools alone preserves persisted [read, grep] and adds custom tool,
	// including across SwitchLeaf onto branches that did not record custom_echo.
	rCustom, err := agent.Resume(context.Background(), store, sessID, agent.WithCustomTools(publicEchoTool("custom_echo")))
	if err != nil {
		t.Fatalf("Resume(WithCustomTools): %v", err)
	}
	assertToolSet(t, "Resume(WithCustomTools)", rCustom.ToolNames(), []string{"read", "grep", "custom_echo"})
	if err := rCustom.SwitchLeaf(context.Background(), leafWithAll); err != nil {
		t.Fatalf("SwitchLeaf on custom session: %v", err)
	}
	assertToolSet(t, "SwitchLeaf after WithCustomTools", rCustom.ToolNames(), []string{"read", "grep", "task", "custom_echo"})
	_ = rCustom.Close()

	// 3. WithDisallowedTools + WithCustomTools narrows persisted built-ins and keeps custom tool.
	rBoth, err := agent.Resume(context.Background(), store, sessID,
		agent.WithDisallowedTools("grep"),
		agent.WithCustomTools(publicEchoTool("custom_echo")),
	)
	if err != nil {
		t.Fatalf("Resume(deny+custom): %v", err)
	}
	assertToolSet(t, "Resume(deny+custom)", rBoth.ToolNames(), []string{"read", "custom_echo"})
	_ = rBoth.Close()

	// 4. WithoutTools + WithCustomTools replaces built-ins with custom-only set
	// and keeps the custom tool across SwitchLeaf.
	rCustomOnly, err := agent.Resume(context.Background(), store, sessID,
		agent.WithoutTools(),
		agent.WithCustomTools(publicEchoTool("custom_echo")),
	)
	if err != nil {
		t.Fatalf("Resume(without+custom): %v", err)
	}
	assertToolSet(t, "Resume(without+custom)", rCustomOnly.ToolNames(), []string{"custom_echo"})
	if err := rCustomOnly.SwitchLeaf(context.Background(), leafWithAll); err != nil {
		t.Fatalf("SwitchLeaf on custom-only session: %v", err)
	}
	assertToolSet(t, "SwitchLeaf after without+custom", rCustomOnly.ToolNames(), []string{"custom_echo"})
	_ = rCustomOnly.Close()

	// 5. WithTools + WithDisallowedTools: deny wins and upper bound holds across SwitchLeaf.
	rAllowDeny, err := agent.Resume(context.Background(), store, sessID,
		agent.WithTools("read", "grep"),
		agent.WithDisallowedTools("grep"),
	)
	if err != nil {
		t.Fatalf("Resume(allow+deny): %v", err)
	}
	assertToolSet(t, "Resume(allow+deny)", rAllowDeny.ToolNames(), []string{"read"})
	if err := rAllowDeny.SwitchLeaf(context.Background(), leafWithAll); err != nil {
		t.Fatalf("SwitchLeaf on allow+deny session: %v", err)
	}
	assertToolSet(t, "SwitchLeaf after allow+deny", rAllowDeny.ToolNames(), []string{"read"})
	_ = rAllowDeny.Close()

	// 6. Sub-agent inherits final narrowed tool set on Resume(WithDisallowedTools).
	var (
		mu         sync.Mutex
		childTools []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body struct {
			Messages []struct {
				Role    string `json:"role"`
				Content any    `json:"content"`
			} `json:"messages"`
			Tools []struct {
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			} `json:"tools"`
		}
		_ = json.Unmarshal(raw, &body)
		isChild := false
		hasToolMsg := false
		for _, m := range body.Messages {
			if m.Role == "tool" {
				hasToolMsg = true
			}
			if m.Role == "system" {
				if s, ok := m.Content.(string); ok && strings.Contains(s, "focused sub-agent") {
					isChild = true
				}
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if isChild {
			var names []string
			for _, tl := range body.Tools {
				names = append(names, tl.Function.Name)
			}
			mu.Lock()
			childTools = names
			mu.Unlock()
			_, _ = io.WriteString(w, "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"child ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
			return
		}
		if hasToolMsg {
			_, _ = io.WriteString(w, "data: {\"id\":\"p2\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"parent ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
			return
		}
		_, _ = io.WriteString(w, "data: {\"id\":\"p1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"tc1\",\"type\":\"function\",\"function\":{\"name\":\"task\",\"arguments\":\"{\\\"description\\\":\\\"check\\\",\\\"prompt\\\":\\\"hi\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()

	rSub, err := agent.Resume(context.Background(), store, sessID,
		agent.WithLeafID(leafWithAll),
		agent.WithDisallowedTools("grep"),
		agent.WithModel("mock"),
		agent.WithBaseURL(srv.URL+"/v1"),
		agent.WithProtocol("openai"),
		agent.WithAPIKey("test-key"),
	)
	if err != nil {
		t.Fatalf("Resume for subagent test: %v", err)
	}
	defer rSub.Close()
	assertToolSet(t, "Resume for subagent", rSub.ToolNames(), []string{"read", "task"})
	if _, err := rSub.Prompt(context.Background(), "delegate"); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	mu.Lock()
	gotChild := childTools
	mu.Unlock()
	assertToolSet(t, "child sub-agent tools", gotChild, []string{"read"})
}

func TestResetPreservesDynamicToolSetAcrossNewRootBranchAndResume(t *testing.T) {
	hermetic(t)
	t.Setenv("OPENROUTER_API_KEY", "test-key")

	t.Run("Reset then AppendUsage then Resume keeps narrowed tools", func(t *testing.T) {
		store := session.NewMemoryStore()
		sess, err := agent.New(
			agent.WithModel("openrouter/free"),
			agent.WithTools("read", "grep"),
			agent.WithSessionStore(store),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		sessID := sess.ID()
		if err := sess.SetTools("read"); err != nil {
			t.Fatalf("SetTools(read): %v", err)
		}
		sess.Reset()
		assertToolSet(t, "after Reset in-memory", sess.ToolNames(), []string{"read"})
		if err := sess.AppendUsage(agent.UsageRecord{Source: "test", InputTokens: 1}); err != nil {
			t.Fatalf("AppendUsage: %v", err)
		}
		_ = sess.Close()

		resumed, err := agent.Resume(context.Background(), store, sessID)
		if err != nil {
			t.Fatalf("Resume: %v", err)
		}
		defer resumed.Close()
		assertToolSet(t, "after Reset+AppendUsage+Resume", resumed.ToolNames(), []string{"read"})
	})

	t.Run("Reset then Prompt preserves old branch tools and new branch tools", func(t *testing.T) {
		srv := newMockLLMServer(t, func(_ recordedRequest) mockLLMResponse {
			return mockLLMResponse{Text: "ok"}
		})
		store := session.NewMemoryStore()
		sess, err := agent.New(
			agent.WithModel("mock-model"),
			agent.WithBaseURL(srv.srv.URL),
			agent.WithProtocol("openai"),
			agent.WithAPIKey("test-key"),
			agent.WithTools("read", "grep"),
			agent.WithSessionStore(store),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		sessID := sess.ID()
		if _, err := sess.Prompt(context.Background(), "turn 1"); err != nil {
			t.Fatalf("Prompt turn 1: %v", err)
		}
		turn1Leaf := sess.LeafID()

		if err := sess.SetTools("read"); err != nil {
			t.Fatalf("SetTools(read): %v", err)
		}
		// Repeated Reset without writes must not create orphan entries.
		trBefore, _ := store.Get(sessID)
		countBefore := len(trBefore.Entries)
		sess.Reset()
		sess.Reset()
		trAfter, _ := store.Get(sessID)
		if len(trAfter.Entries) != countBefore {
			t.Fatalf("repeated Reset wrote %d orphan entries", len(trAfter.Entries)-countBefore)
		}

		if _, err := sess.Prompt(context.Background(), "turn 2"); err != nil {
			t.Fatalf("Prompt turn 2: %v", err)
		}
		_ = sess.Close()

		resumed, err := agent.Resume(context.Background(), store, sessID,
			agent.WithBaseURL(srv.srv.URL),
			agent.WithProtocol("openai"),
			agent.WithAPIKey("test-key"),
		)
		if err != nil {
			t.Fatalf("Resume: %v", err)
		}
		defer resumed.Close()
		assertToolSet(t, "resumed new root branch", resumed.ToolNames(), []string{"read"})

		if err := resumed.SwitchLeaf(context.Background(), turn1Leaf); err != nil {
			t.Fatalf("SwitchLeaf(turn1Leaf): %v", err)
		}
		assertToolSet(t, "switched back to old branch", resumed.ToolNames(), []string{"read", "grep"})
	})

	t.Run("Reset then SetModel and SetThinkingLevel preserve narrowed tools", func(t *testing.T) {
		store := session.NewMemoryStore()
		sess, err := agent.New(
			agent.WithModel("openrouter/free"),
			agent.WithTools("read", "grep"),
			agent.WithSessionStore(store),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		sessID := sess.ID()
		if err := sess.SetTools("read"); err != nil {
			t.Fatalf("SetTools(read): %v", err)
		}
		sess.Reset()
		if err := sess.SetModel("openrouter/other"); err != nil {
			t.Fatalf("SetModel: %v", err)
		}
		sess.Reset()
		if err := sess.SetThinkingLevel("high"); err != nil {
			t.Fatalf("SetThinkingLevel: %v", err)
		}
		_ = sess.Close()

		resumed, err := agent.Resume(context.Background(), store, sessID)
		if err != nil {
			t.Fatalf("Resume: %v", err)
		}
		defer resumed.Close()
		assertToolSet(t, "after Reset+SetThinkingLevel+Resume", resumed.ToolNames(), []string{"read"})
	})
}
