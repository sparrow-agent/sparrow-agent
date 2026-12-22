package agent_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/sparrow-agent/sparrow-agent/agent"
	"github.com/sparrow-agent/sparrow-agent/session"
	"github.com/sparrow-agent/sparrow-agent/trust"
)

type sampleExtension struct {
	name      string
	hookFired *atomic.Bool
}

func (e sampleExtension) Name() string { return e.name }

func (e sampleExtension) Register(r *agent.ExtensionRegistry) error {
	r.AddTools(agent.Tool{
		Name:        "ext_echo",
		Description: "echoes msg from extension",
		Schema:      json.RawMessage(`{"type":"object","properties":{"msg":{"type":"string"}},"required":["msg"]}`),
		Execute: func(_ context.Context, call agent.ToolCall, _ func(agent.ToolResult)) (agent.ToolResult, error) {
			var a struct {
				Msg string `json:"msg"`
			}
			_ = json.Unmarshal(call.Arguments, &a)
			return agent.ToolResult{
				Content: []agent.ToolResultContent{{Type: agent.ToolResultContentText, Text: "ext:" + a.Msg}},
			}, nil
		},
	})
	r.AddHooks(agent.Hooks{
		BeforeAgentStart: func(_ context.Context, _ *agent.BeforeAgentStartEvent) (*agent.BeforeAgentStartResult, error) {
			e.hookFired.Store(true)
			return &agent.BeforeAgentStartResult{AppendSystemPrompt: "EXT_EPHEMERAL_RULE"}, nil
		},
	})
	return nil
}

func TestHooksAndExtensionLifecycle(t *testing.T) {
	hermetic(t)

	// Extension validation checks.
	if _, err := agent.New(agent.WithModel("mock-model"), agent.WithoutTools(), agent.WithExtensions(nil)); err == nil {
		t.Fatal("nil extension should fail New")
	}
	var typedNilExt *sampleExtension
	if _, err := agent.New(agent.WithModel("mock-model"), agent.WithoutTools(), agent.WithExtensions(typedNilExt)); err == nil {
		t.Fatal("typed-nil extension should fail New without panicking")
	}
	if _, err := agent.New(agent.WithModel("mock-model"), agent.WithoutTools(), agent.WithApprovalTools("nonexistent_tool")); err == nil {
		t.Fatal("unknown tool in WithApprovalTools should fail New")
	}
	var fired atomic.Bool
	dup := sampleExtension{name: "dup", hookFired: &fired}
	if _, err := agent.New(agent.WithModel("mock-model"), agent.WithoutTools(), agent.WithExtensions(dup, dup)); err == nil {
		t.Fatal("duplicate extension name should fail New")
	}

	var (
		mu       sync.Mutex
		requests []openaiRequest
		turn     int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req openaiRequest
		_ = json.Unmarshal(raw, &req)

		mu.Lock()
		turn++
		cur := turn
		requests = append(requests, req)
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)

		switch cur {
		case 1:
			writeSSE(w, flusher, map[string]any{
				"id":    "c1",
				"model": "mock-model",
				"choices": []any{map[string]any{
					"delta": map[string]any{
						"role": "assistant",
						"tool_calls": []any{
							map[string]any{
								"index": 0,
								"id":    "tc_rewrite",
								"type":  "function",
								"function": map[string]any{
									"name":      "ext_echo",
									"arguments": `{"msg":"orig"}`,
								},
							},
							map[string]any{
								"index": 1,
								"id":    "tc_blocked",
								"type":  "function",
								"function": map[string]any{
									"name":      "blocked_tool",
									"arguments": `{}`,
								},
							},
						},
					},
				}},
			})
			writeSSE(w, flusher, map[string]any{
				"id":      "c1",
				"model":   "mock-model",
				"choices": []any{map[string]any{"delta": map[string]any{}, "finish_reason": "tool_calls"}},
			})
		default:
			writeSSE(w, flusher, map[string]any{
				"id":      "c2",
				"model":   "mock-model",
				"choices": []any{map[string]any{"delta": map[string]any{"role": "assistant", "content": "all-done"}}},
			})
			writeSSE(w, flusher, map[string]any{
				"id":      "c2",
				"model":   "mock-model",
				"choices": []any{map[string]any{"delta": map[string]any{}, "finish_reason": "stop"}},
			})
		}
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	}))
	defer srv.Close()

	store := session.NewMemoryStore()
	var blockedToolRan atomic.Bool
	var approvalCalledForBlocked atomic.Bool

	blockedTool := agent.Tool{
		Name:        "blocked_tool",
		Description: "should be blocked by OnToolCall",
		Schema:      json.RawMessage(`{"type":"object","properties":{}}`),
		Execute: func(_ context.Context, _ agent.ToolCall, _ func(agent.ToolResult)) (agent.ToolResult, error) {
			blockedToolRan.Store(true)
			return agent.ToolResult{Content: []agent.ToolResultContent{{Type: agent.ToolResultContentText, Text: "should-not-run"}}}, nil
		},
	}

	var extFired atomic.Bool
	sess, err := agent.New(
		agent.WithModel("mock-model"),
		agent.WithBaseURL(srv.URL),
		agent.WithProtocol("openai"),
		agent.WithAPIKey("test-key"),
		agent.WithoutTools(),
		agent.WithCustomTools(blockedTool),
		agent.WithSessionStore(store),
		agent.WithExtensions(sampleExtension{name: "sample", hookFired: &extFired}),
		agent.WithApprovalTools("blocked_tool"),
		agent.WithApprovalHandler(func(_ context.Context, req agent.ApprovalRequest) (agent.ApprovalDecision, error) {
			if req.ToolName == "blocked_tool" {
				approvalCalledForBlocked.Store(true)
			}
			return agent.ApprovalDecision{Allow: true}, nil
		}),
		agent.WithHooks(agent.Hooks{
			OnContext: func(_ context.Context, ev *agent.ContextEvent) (*agent.ContextResult, error) {
				sys := ev.SystemPrompt + "\nON_CONTEXT_INJECTED"
				// Redact "SECRET" in outbound user messages without changing disk.
				msgs := ev.Messages
				for i := range msgs {
					for j := range msgs[i].Content {
						if msgs[i].Content[j].Type == agent.ContentPartText {
							msgs[i].Content[j].Text = strings.ReplaceAll(msgs[i].Content[j].Text, "SECRET", "[REDACTED]")
						}
					}
				}
				return &agent.ContextResult{SystemPrompt: &sys, Messages: msgs}, nil
			},
			OnToolCall: func(_ context.Context, ev *agent.ToolCallEvent) (*agent.ToolCallDecision, error) {
				if ev.ToolName == "ext_echo" {
					return &agent.ToolCallDecision{UpdatedArgs: json.RawMessage(`{"msg":"rewritten"}`)}, nil
				}
				if ev.ToolName == "blocked_tool" {
					return &agent.ToolCallDecision{Block: true, Reason: "blocked by policy hook"}, nil
				}
				return nil, nil
			},
			OnToolResult: func(_ context.Context, ev *agent.ToolResultEvent) (*agent.ToolResultOverride, error) {
				if ev.ToolName == "ext_echo" {
					c := []agent.ToolResultContent{{Type: agent.ToolResultContentText, Text: ev.Result.Content[0].Text + "+hooked"}}
					return &agent.ToolResultOverride{Content: &c}, nil
				}
				return nil, nil
			},
		}),
	)
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}
	defer sess.Close()

	reply, err := sess.Prompt(context.Background(), "please handle SECRET")
	if err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	if reply != "all-done" {
		t.Fatalf("reply = %q, want all-done", reply)
	}
	if !extFired.Load() {
		t.Fatal("extension BeforeAgentStart hook did not fire")
	}
	if blockedToolRan.Load() {
		t.Fatal("blocked_tool should not have executed")
	}
	if approvalCalledForBlocked.Load() {
		t.Fatal("approval handler must be skipped when OnToolCall blocks")
	}

	mu.Lock()
	reqs := append([]openaiRequest(nil), requests...)
	mu.Unlock()
	if len(reqs) != 2 {
		t.Fatalf("requests = %d, want 2", len(reqs))
	}

	// Verify ephemeral system prompt from BeforeAgentStart + OnContext reached the model.
	sys0 := contentAsString(reqs[0].Messages[0].Content)
	if !strings.Contains(sys0, "EXT_EPHEMERAL_RULE") || !strings.Contains(sys0, "ON_CONTEXT_INJECTED") {
		t.Fatalf("system prompt missing hook injections: %q", sys0)
	}
	// Verify outbound user message was redacted by OnContext.
	user0 := contentAsString(reqs[0].Messages[1].Content)
	if strings.Contains(user0, "SECRET") || !strings.Contains(user0, "[REDACTED]") {
		t.Fatalf("OnContext failed to redact outbound user message: %q", user0)
	}
	// Verify turn 2 kept tool calls intact AND carried rewritten+hooked tool result.
	if err := validateOpenAIToolPairs(reqs[1].Messages); err != nil {
		t.Fatalf("turn 2 tool pairs invalid after OnContext: %v", err)
	}
	var sawHookedResult, sawBlockedReason bool
	for _, m := range reqs[1].Messages {
		if m.Role == "tool" {
			s := contentAsString(m.Content)
			if strings.Contains(s, "ext:rewritten+hooked") {
				sawHookedResult = true
			}
			if strings.Contains(s, "blocked by policy hook") {
				sawBlockedReason = true
			}
		}
	}
	if !sawHookedResult || !sawBlockedReason {
		t.Fatalf("tool results mismatch: hooked=%v blocked=%v", sawHookedResult, sawBlockedReason)
	}

	// Verify persisted disk history was NOT mutated by OnContext or BeforeAgentStart.
	tr, err := store.Get(sess.ID())
	if err != nil {
		t.Fatalf("store.Get: %v", err)
	}
	if strings.Contains(tr.Header.SystemPrompt, "EXT_EPHEMERAL_RULE") {
		t.Fatal("ephemeral BeforeAgentStart prompt leaked into persisted header")
	}
	if tr.Entries[0].Message == nil || !strings.Contains(tr.Entries[0].Message.Text(), "SECRET") {
		t.Fatalf("persisted user message was mutated by OnContext: %+v", tr.Entries[0].Message)
	}
}

func TestBeforeAgentStartCancelSkipsRunAndPersistence(t *testing.T) {
	hermetic(t)
	var hits atomic.Int32
	srv := newMockLLMServer(t, func(_ recordedRequest) mockLLMResponse {
		hits.Add(1)
		return mockLLMResponse{Text: "nope"}
	})
	store := session.NewMemoryStore()
	sess, err := agent.New(newOpenAIMockOptions(srv,
		agent.WithSessionStore(store),
		agent.WithHooks(agent.Hooks{
			BeforeAgentStart: func(_ context.Context, _ *agent.BeforeAgentStartEvent) (*agent.BeforeAgentStartResult, error) {
				return &agent.BeforeAgentStartResult{Cancel: true, CancelReason: "policy gate denied"}, nil
			},
		}),
	)...)
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}
	defer sess.Close()

	_, err = sess.Prompt(context.Background(), "hello")
	if err == nil || !strings.Contains(err.Error(), "policy gate denied") {
		t.Fatalf("Prompt err = %v, want policy gate denied", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("LLM hits = %d, want 0", hits.Load())
	}
	tr, err := store.Get(sess.ID())
	if err != nil {
		t.Fatal(err)
	}
	if len(tr.Entries) != 0 {
		t.Fatalf("canceled run persisted %d entries, want 0", len(tr.Entries))
	}
}

func TestApprovalScopesSessionIsolationAndAbort(t *testing.T) {
	hermetic(t)

	workDir := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(workDir); err == nil {
		workDir = resolved
	}
	trustPath := filepath.Join(t.TempDir(), "trust.json")
	trustMgr, err := trust.NewManager(trustPath)
	if err != nil {
		t.Fatalf("trust.NewManager: %v", err)
	}

	// Mock server that always asks to call custom "deploy" tool on turn 1, then replies "ok" on turn 2.
	makeToolServer := func(t *testing.T) *httptest.Server {
		t.Helper()
		var mu sync.Mutex
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			var req openaiRequest
			_ = json.Unmarshal(raw, &req)
			mu.Lock()
			err := validateOpenAIToolPairs(req.Messages)
			mu.Unlock()
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}

			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			msgs := stripSystemReminders(req.Messages)
			last := msgs[len(msgs)-1]
			if last.Role == "user" {
				writeSSE(w, flusher, map[string]any{
					"id":    "c1",
					"model": "mock-model",
					"choices": []any{map[string]any{
						"delta": map[string]any{
							"role": "assistant",
							"tool_calls": []any{map[string]any{
								"index": 0,
								"id":    "tc_deploy",
								"type":  "function",
								"function": map[string]any{
									"name":      "deploy",
									"arguments": `{"env":"prod"}`,
								},
							}},
						},
					}},
				})
				writeSSE(w, flusher, map[string]any{
					"id":      "c1",
					"model":   "mock-model",
					"choices": []any{map[string]any{"delta": map[string]any{}, "finish_reason": "tool_calls"}},
				})
			} else {
				writeSSE(w, flusher, map[string]any{
					"id":      "c2",
					"model":   "mock-model",
					"choices": []any{map[string]any{"delta": map[string]any{"role": "assistant", "content": "done"}}},
				})
				writeSSE(w, flusher, map[string]any{
					"id":      "c2",
					"model":   "mock-model",
					"choices": []any{map[string]any{"delta": map[string]any{}, "finish_reason": "stop"}},
				})
			}
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
			if flusher != nil {
				flusher.Flush()
			}
		}))
	}

	deployTool := agent.Tool{
		Name:        "deploy",
		Description: "deploy app",
		Schema:      json.RawMessage(`{"type":"object","properties":{"env":{"type":"string"}}}`),
		Execute: func(_ context.Context, _ agent.ToolCall, _ func(agent.ToolResult)) (agent.ToolResult, error) {
			return agent.ToolResult{Content: []agent.ToolResultContent{{Type: agent.ToolResultContentText, Text: "deployed"}}}, nil
		},
	}

	// 1. ApprovalScopeOnce prompts every time.
	srvOnce := makeToolServer(t)
	defer srvOnce.Close()
	var oncePrompts atomic.Int32
	sessOnce, err := agent.New(
		agent.WithModel("mock-model"),
		agent.WithBaseURL(srvOnce.URL),
		agent.WithProtocol("openai"),
		agent.WithAPIKey("test-key"),
		agent.WithWorkingDir(workDir),
		agent.WithoutTools(),
		agent.WithCustomTools(deployTool),
		agent.WithTrustManager(trustMgr),
		agent.WithApprovalTools("deploy"),
		agent.WithApprovalHandler(func(_ context.Context, _ agent.ApprovalRequest) (agent.ApprovalDecision, error) {
			oncePrompts.Add(1)
			return agent.ApprovalDecision{Allow: true, Scope: agent.ApprovalScopeOnce}, nil
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer sessOnce.Close()
	if _, err := sessOnce.Prompt(context.Background(), "go 1"); err != nil {
		t.Fatal(err)
	}
	if _, err := sessOnce.Prompt(context.Background(), "go 2"); err != nil {
		t.Fatal(err)
	}
	if oncePrompts.Load() != 2 {
		t.Fatalf("ApprovalScopeOnce prompts = %d, want 2", oncePrompts.Load())
	}

	// 2. ApprovalScopeSession trusts ONLY Session A; Session B sharing trustMgr STILL prompts, and trust.json stays untouched.
	srvSess := makeToolServer(t)
	defer srvSess.Close()
	var promptsA, promptsB atomic.Int32
	sessA, err := agent.New(
		agent.WithModel("mock-model"),
		agent.WithBaseURL(srvSess.URL),
		agent.WithProtocol("openai"),
		agent.WithAPIKey("test-key"),
		agent.WithWorkingDir(workDir),
		agent.WithoutTools(),
		agent.WithCustomTools(deployTool),
		agent.WithTrustManager(trustMgr),
		agent.WithApprovalTools("deploy"),
		agent.WithApprovalHandler(func(_ context.Context, _ agent.ApprovalRequest) (agent.ApprovalDecision, error) {
			promptsA.Add(1)
			return agent.ApprovalDecision{Allow: true, Scope: agent.ApprovalScopeSession}, nil
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer sessA.Close()

	sessB, err := agent.New(
		agent.WithModel("mock-model"),
		agent.WithBaseURL(srvSess.URL),
		agent.WithProtocol("openai"),
		agent.WithAPIKey("test-key"),
		agent.WithWorkingDir(workDir),
		agent.WithoutTools(),
		agent.WithCustomTools(deployTool),
		agent.WithTrustManager(trustMgr),
		agent.WithApprovalTools("deploy"),
		agent.WithApprovalHandler(func(_ context.Context, _ agent.ApprovalRequest) (agent.ApprovalDecision, error) {
			promptsB.Add(1)
			return agent.ApprovalDecision{Allow: true, Scope: agent.ApprovalScopeOnce}, nil
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer sessB.Close()

	if _, err := sessA.Prompt(context.Background(), "a1"); err != nil {
		t.Fatal(err)
	}
	if _, err := sessA.Prompt(context.Background(), "a2"); err != nil {
		t.Fatal(err)
	}
	if promptsA.Load() != 1 {
		t.Fatalf("Session A prompts = %d, want 1", promptsA.Load())
	}
	if trustMgr.IsTrusted(workDir) {
		t.Fatal("ApprovalScopeSession must NOT write trust to trustMgr")
	}
	if _, err := sessB.Prompt(context.Background(), "b1"); err != nil {
		t.Fatal(err)
	}
	if promptsB.Load() != 1 {
		t.Fatalf("Session B prompts = %d, want 1 (must be isolated from Session A)", promptsB.Load())
	}

	// 3. ApprovalScopeDirectory persists to trustMgr, triggers OnProjectTrust, and auto-allows Session C.
	var trustHookFired atomic.Bool
	sessDir, err := agent.New(
		agent.WithModel("mock-model"),
		agent.WithBaseURL(srvSess.URL),
		agent.WithProtocol("openai"),
		agent.WithAPIKey("test-key"),
		agent.WithWorkingDir(workDir),
		agent.WithoutTools(),
		agent.WithCustomTools(deployTool),
		agent.WithTrustManager(trustMgr),
		agent.WithApprovalTools("deploy"),
		agent.WithApprovalHandler(func(_ context.Context, _ agent.ApprovalRequest) (agent.ApprovalDecision, error) {
			return agent.ApprovalDecision{Allow: true, Scope: agent.ApprovalScopeDirectory}, nil
		}),
		agent.WithHooks(agent.Hooks{
			OnProjectTrust: func(_ context.Context, ev *agent.ProjectTrustEvent) error {
				if ev.Decision == trust.Trusted && ev.Source == "approval_handler" {
					trustHookFired.Store(true)
				}
				return nil
			},
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer sessDir.Close()
	if _, err := sessDir.Prompt(context.Background(), "trust dir"); err != nil {
		t.Fatal(err)
	}
	if !trustHookFired.Load() {
		t.Fatal("OnProjectTrust hook did not fire")
	}
	if !trustMgr.IsTrusted(workDir) {
		t.Fatal("trustMgr should now trust workDir")
	}

	var promptsC atomic.Int32
	sessC, err := agent.New(
		agent.WithModel("mock-model"),
		agent.WithBaseURL(srvSess.URL),
		agent.WithProtocol("openai"),
		agent.WithAPIKey("test-key"),
		agent.WithWorkingDir(workDir),
		agent.WithoutTools(),
		agent.WithCustomTools(deployTool),
		agent.WithTrustManager(trustMgr),
		agent.WithApprovalTools("deploy"),
		agent.WithApprovalHandler(func(_ context.Context, _ agent.ApprovalRequest) (agent.ApprovalDecision, error) {
			promptsC.Add(1)
			return agent.ApprovalDecision{Allow: false}, nil
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer sessC.Close()
	if _, err := sessC.Prompt(context.Background(), "auto allow"); err != nil {
		t.Fatal(err)
	}
	if promptsC.Load() != 0 {
		t.Fatalf("Session C prompted %d times after ApprovalScopeDirectory, want 0", promptsC.Load())
	}

	// 4. Abort while blocked in ApprovalHandler cancels ctx and repairs tool calls cleanly.
	inApproval := make(chan struct{})
	approvalAborted := make(chan struct{})
	freshTrust := trust.NewMemoryManager()
	sessAbort, err := agent.New(
		agent.WithModel("mock-model"),
		agent.WithBaseURL(srvSess.URL),
		agent.WithProtocol("openai"),
		agent.WithAPIKey("test-key"),
		agent.WithWorkingDir(workDir),
		agent.WithoutTools(),
		agent.WithCustomTools(deployTool),
		agent.WithTrustManager(freshTrust),
		agent.WithApprovalTools("deploy"),
		agent.WithApprovalHandler(func(ctx context.Context, _ agent.ApprovalRequest) (agent.ApprovalDecision, error) {
			close(inApproval)
			<-ctx.Done()
			close(approvalAborted)
			return agent.ApprovalDecision{}, ctx.Err()
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer sessAbort.Close()

	runDone := make(chan error, 1)
	go func() {
		_, err := sessAbort.Prompt(context.Background(), "trigger approval")
		runDone <- err
	}()
	<-inApproval
	sessAbort.Abort()
	<-approvalAborted
	if err := <-runDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("aborted approval Prompt err = %v, want context.Canceled", err)
	}
	if err := sessAbort.WaitForIdle(context.Background()); err != nil {
		t.Fatalf("WaitForIdle after approval abort: %v", err)
	}
}

func TestBeforeCompactHookCancelAndInstructions(t *testing.T) {
	hermetic(t)

	var (
		mu             sync.Mutex
		summaryPrompts []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req openaiRequest
		_ = json.Unmarshal(raw, &req)

		isSummary := false
		for _, m := range req.Messages {
			txt := contentAsString(m.Content)
			if strings.Contains(txt, "<conversation>") {
				isSummary = true
				mu.Lock()
				summaryPrompts = append(summaryPrompts, txt)
				mu.Unlock()
			}
		}

		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		reply := "reply " + strings.Repeat("x", 1200)
		if isSummary {
			reply = "compacted summary"
		}
		writeSSE(w, flusher, map[string]any{
			"id":      "c1",
			"model":   "mock-model",
			"choices": []any{map[string]any{"delta": map[string]any{"role": "assistant", "content": reply}}},
		})
		writeSSE(w, flusher, map[string]any{
			"id":      "c1",
			"model":   "mock-model",
			"choices": []any{map[string]any{"delta": map[string]any{}, "finish_reason": "stop"}},
		})
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	}))
	defer srv.Close()

	// 1. Cancel compaction via BeforeCompact.
	var cancelFired atomic.Int32
	sessCancel, err := agent.New(
		agent.WithModel("mock-model"),
		agent.WithBaseURL(srv.URL),
		agent.WithProtocol("openai"),
		agent.WithAPIKey("test-key"),
		agent.WithoutTools(),
		agent.WithContextWindow(400),
		agent.WithHooks(agent.Hooks{
			BeforeCompact: func(_ context.Context, ev *agent.BeforeCompactEvent) (*agent.BeforeCompactResult, error) {
				cancelFired.Add(1)
				return &agent.BeforeCompactResult{Cancel: true, CancelReason: "hold compaction"}, nil
			},
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer sessCancel.Close()

	for i := 0; i < 3; i++ {
		if _, err := sessCancel.Prompt(context.Background(), strings.Repeat("a", 800)); err != nil {
			t.Fatalf("Prompt %d: %v", i, err)
		}
	}
	if cancelFired.Load() == 0 {
		t.Fatal("BeforeCompact hook should have fired on small context window")
	}
	mu.Lock()
	if len(summaryPrompts) != 0 {
		mu.Unlock()
		t.Fatalf("compaction should have been canceled, but saw %d summary prompts", len(summaryPrompts))
	}
	mu.Unlock()

	// 2. Inject custom instructions via BeforeCompact (exceeds KeepRecentTokens=20000).
	instr := "FOCUS_ON_API_CONTRACTS"
	sessInstr, err := agent.New(
		agent.WithModel("mock-model"),
		agent.WithBaseURL(srv.URL),
		agent.WithProtocol("openai"),
		agent.WithAPIKey("test-key"),
		agent.WithoutTools(),
		agent.WithContextWindow(400),
		agent.WithHooks(agent.Hooks{
			BeforeCompact: func(_ context.Context, ev *agent.BeforeCompactEvent) (*agent.BeforeCompactResult, error) {
				return &agent.BeforeCompactResult{Instructions: &instr}, nil
			},
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer sessInstr.Close()

	for i := 0; i < 4; i++ {
		if _, err := sessInstr.Prompt(context.Background(), strings.Repeat("b", 35000)); err != nil {
			t.Fatalf("Prompt %d: %v", i, err)
		}
	}

	mu.Lock()
	gotPrompts := append([]string(nil), summaryPrompts...)
	mu.Unlock()
	if len(gotPrompts) == 0 {
		t.Fatal("expected auto-compaction summarization prompt to be sent")
	}
	foundInstr := false
	for _, p := range gotPrompts {
		if strings.Contains(p, "FOCUS_ON_API_CONTRACTS") {
			foundInstr = true
			break
		}
	}
	if !foundInstr {
		t.Fatalf("BeforeCompact custom instructions missing from summary prompt: %q", gotPrompts[0])
	}
}

func TestSubagentInheritsApprovalAndToolHooks(t *testing.T) {
	hermetic(t)

	workDir := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(workDir); err == nil {
		workDir = resolved
	}

	var mu sync.Mutex
	var callNum int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req openaiRequest
		_ = json.Unmarshal(raw, &req)

		mu.Lock()
		callNum++
		cur := callNum
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)

		switch cur {
		case 1:
			// Parent invokes task sub-agent.
			writeSSE(w, flusher, map[string]any{
				"id":    "p1",
				"model": "mock-model",
				"choices": []any{map[string]any{
					"delta": map[string]any{
						"role": "assistant",
						"tool_calls": []any{map[string]any{
							"index": 0,
							"id":    "tc_task",
							"type":  "function",
							"function": map[string]any{
								"name":      "task",
								"arguments": `{"description":"run cmd","prompt":"run bash echo hi"}`,
							},
						}},
					},
				}},
			})
			writeSSE(w, flusher, map[string]any{
				"id":      "p1",
				"model":   "mock-model",
				"choices": []any{map[string]any{"delta": map[string]any{}, "finish_reason": "tool_calls"}},
			})
		case 2:
			// Child sub-agent attempts to run bash.
			writeSSE(w, flusher, map[string]any{
				"id":    "c1",
				"model": "mock-model",
				"choices": []any{map[string]any{
					"delta": map[string]any{
						"role": "assistant",
						"tool_calls": []any{map[string]any{
							"index": 0,
							"id":    "tc_child_bash",
							"type":  "function",
							"function": map[string]any{
								"name":      "bash",
								"arguments": `{"command":"echo should-not-bypass"}`,
							},
						}},
					},
				}},
			})
			writeSSE(w, flusher, map[string]any{
				"id":      "c1",
				"model":   "mock-model",
				"choices": []any{map[string]any{"delta": map[string]any{}, "finish_reason": "tool_calls"}},
			})
		default:
			writeSSE(w, flusher, map[string]any{
				"id":      "done",
				"model":   "mock-model",
				"choices": []any{map[string]any{"delta": map[string]any{"role": "assistant", "content": "finished"}}},
			})
			writeSSE(w, flusher, map[string]any{
				"id":      "done",
				"model":   "mock-model",
				"choices": []any{map[string]any{"delta": map[string]any{}, "finish_reason": "stop"}},
			})
		}
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	}))
	defer srv.Close()

	var childBashApproved atomic.Int32
	var childBashHooked atomic.Int32
	sess, err := agent.New(
		agent.WithModel("mock-model"),
		agent.WithBaseURL(srv.URL),
		agent.WithProtocol("openai"),
		agent.WithAPIKey("test-key"),
		agent.WithWorkingDir(workDir),
		agent.WithTools("task", "bash"),
		agent.WithApprovalHandler(func(_ context.Context, req agent.ApprovalRequest) (agent.ApprovalDecision, error) {
			if req.ToolName == "bash" {
				childBashApproved.Add(1)
			}
			return agent.ApprovalDecision{Allow: false, Reason: "subagent bash denied"}, nil
		}),
		agent.WithHooks(agent.Hooks{
			OnToolCall: func(_ context.Context, ev *agent.ToolCallEvent) (*agent.ToolCallDecision, error) {
				if ev.ToolName == "bash" {
					childBashHooked.Add(1)
				}
				return nil, nil
			},
		}),
	)
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}
	defer sess.Close()

	if _, err := sess.Prompt(context.Background(), "delegate to subagent"); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	if childBashHooked.Load() == 0 {
		t.Fatal("sub-agent bash call bypassed OnToolCall hook")
	}
	if childBashApproved.Load() == 0 {
		t.Fatal("sub-agent bash call bypassed ApprovalHandler")
	}
}
