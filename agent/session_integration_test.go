package agent_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sparrow-agent/sparrow-agent/agent"
	"github.com/sparrow-agent/sparrow-agent/session"
)

type recordedRequest struct {
	Model    string `json:"model"`
	Messages []struct {
		Role    string `json:"role"`
		Content any    `json:"content"`
	} `json:"messages"`
}

func contentAsString(v any) string {
	switch c := v.(type) {
	case string:
		return c
	case []any:
		var parts []string
		for _, item := range c {
			if m, ok := item.(map[string]any); ok {
				if txt, ok := m["text"].(string); ok {
					parts = append(parts, txt)
				}
			}
		}
		return strings.Join(parts, "")
	default:
		b, _ := json.Marshal(v)
		return string(b)
	}
}

type mockLLMResponse struct {
	Text         string
	InputTokens  int
	OutputTokens int
}

type mockLLMServer struct {
	srv      *httptest.Server
	mu       sync.Mutex
	requests []recordedRequest
}

func newMockLLMServer(t *testing.T, handler func(req recordedRequest) mockLLMResponse) *mockLLMServer {
	t.Helper()
	m := &mockLLMServer{}
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var rec recordedRequest
		_ = json.Unmarshal(raw, &rec)

		m.mu.Lock()
		m.requests = append(m.requests, rec)
		m.mu.Unlock()

		resp := handler(rec)
		if resp.InputTokens == 0 {
			resp.InputTokens = 10
		}
		if resp.OutputTokens == 0 {
			resp.OutputTokens = 5
		}

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)

		model := rec.Model
		if model == "" {
			model = "mock-model"
		}
		writeSSEChunk := func(payload any) {
			b, _ := json.Marshal(payload)
			_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
		}

		writeSSEChunk(map[string]any{
			"id":      "chatcmpl-mock",
			"model":   model,
			"choices": []any{map[string]any{"delta": map[string]any{"role": "assistant"}}},
		})
		writeSSEChunk(map[string]any{
			"id":      "chatcmpl-mock",
			"model":   model,
			"choices": []any{map[string]any{"delta": map[string]any{"content": resp.Text}}},
		})
		writeSSEChunk(map[string]any{
			"id":      "chatcmpl-mock",
			"model":   model,
			"choices": []any{map[string]any{"delta": map[string]any{}, "finish_reason": "stop"}},
		})
		writeSSEChunk(map[string]any{
			"id":      "chatcmpl-mock",
			"model":   model,
			"choices": []any{},
			"usage": map[string]any{
				"prompt_tokens":     resp.InputTokens,
				"completion_tokens": resp.OutputTokens,
			},
		})
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *mockLLMServer) Requests() []recordedRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]recordedRequest, len(m.requests))
	copy(out, m.requests)
	return out
}

func newOpenAIMockOptions(srv *mockLLMServer, opts ...agent.Option) []agent.Option {
	base := []agent.Option{
		agent.WithModel("mock-model"),
		agent.WithBaseURL(srv.srv.URL),
		agent.WithProtocol("openai"),
		agent.WithAPIKey("test-key"),
		agent.WithoutTools(),
		agent.WithSystemPrompt("be concise"),
	}
	return append(base, opts...)
}

func TestSessionInMemoryHasNoPersistenceSideEffects(t *testing.T) {
	hermetic(t)
	srv := newMockLLMServer(t, func(req recordedRequest) mockLLMResponse {
		return mockLLMResponse{Text: "mem-reply"}
	})
	sess, err := agent.New(newOpenAIMockOptions(srv)...)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer sess.Close()

	if sess.ID() != "" {
		t.Errorf("in-memory ID() = %q, want empty", sess.ID())
	}
	if sess.LeafID() != "" {
		t.Errorf("in-memory LeafID() = %q, want empty", sess.LeafID())
	}
	if err := sess.SwitchLeaf(context.Background(), ""); err == nil {
		t.Error("SwitchLeaf on in-memory session should return error")
	}

	reply, err := sess.Prompt(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	if reply != "mem-reply" {
		t.Errorf("reply = %q, want mem-reply", reply)
	}

	sessionsDir := filepath.Join(os.Getenv("SPARROW_HOME"), "sessions")
	if _, err := os.Stat(sessionsDir); !os.IsNotExist(err) {
		t.Errorf("in-memory session must not create %s (stat err=%v)", sessionsDir, err)
	}
}

func TestSessionPersistenceLifecycleAndReset(t *testing.T) {
	hermetic(t)
	store, err := session.NewFileStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	projDir := t.TempDir()
	resolvedProjDir, err := filepath.EvalSymlinks(projDir)
	if err != nil {
		resolvedProjDir = projDir
	}

	turn := 0
	srv := newMockLLMServer(t, func(req recordedRequest) mockLLMResponse {
		turn++
		return mockLLMResponse{Text: fmt.Sprintf("reply-%d", turn)}
	})

	sess, err := agent.New(newOpenAIMockOptions(srv,
		agent.WithSessionStore(store),
		agent.WithSessionID("life-001"),
		agent.WithWorkingDir(projDir),
	)...)
	if err != nil {
		t.Fatalf("New persisted: %v", err)
	}
	if sess.ID() != "life-001" {
		t.Fatalf("ID() = %q, want life-001", sess.ID())
	}
	if sess.LeafID() != "" {
		t.Fatalf("initial LeafID() = %q, want empty", sess.LeafID())
	}

	// Creating with an existing ID must fail with ErrSessionExists.
	if _, dupErr := agent.New(newOpenAIMockOptions(srv,
		agent.WithSessionStore(store),
		agent.WithSessionID("life-001"),
		agent.WithWorkingDir(projDir),
	)...); !errors.Is(dupErr, session.ErrSessionExists) {
		t.Fatalf("duplicate WithSessionID err = %v, want ErrSessionExists", dupErr)
	}

	// Empty persisted session must already be visible in List().
	listed, err := store.List(session.ListFilter{Cwd: projDir})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(listed) != 1 || listed[0].ID != "life-001" {
		t.Fatalf("List(Cwd) before Prompt = %+v, want [life-001]", listed)
	}

	if _, err := sess.Prompt(context.Background(), "turn-one question"); err != nil {
		t.Fatalf("Prompt 1: %v", err)
	}
	firstLeaf := sess.LeafID()
	if firstLeaf == "" {
		t.Fatal("LeafID() after Prompt 1 should be non-empty")
	}

	listed, err = store.List(session.ListFilter{Cwd: projDir})
	if err != nil {
		t.Fatalf("List after Prompt: %v", err)
	}
	if len(listed) != 1 || listed[0].MessageCount != 2 {
		t.Fatalf("listed after Prompt = %+v, want MessageCount=2", listed)
	}
	groups := session.GroupByCwd(listed)
	if len(groups) != 1 || groups[0].Cwd != resolvedProjDir {
		t.Fatalf("GroupByCwd = %+v, want cwd=%q", groups, resolvedProjDir)
	}
	_ = sess.Close()

	// Resume and continue turn 2, verifying context includes turn 1.
	resumed, err := agent.Resume(context.Background(), store, "life-001",
		agent.WithBaseURL(srv.srv.URL),
		agent.WithProtocol("openai"),
		agent.WithAPIKey("test-key"),
		agent.WithoutTools(),
		agent.WithModel("mock-model-v2"),
		agent.WithThinkingLevel("high"),
	)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	defer resumed.Close()

	if resumed.Model() != "mock-model-v2" {
		t.Errorf("resumed.Model() = %q, want mock-model-v2", resumed.Model())
	}

	if _, err := resumed.Prompt(context.Background(), "turn-two question"); err != nil {
		t.Fatalf("Prompt 2: %v", err)
	}

	reqs := srv.Requests()
	lastReq := reqs[len(reqs)-1]
	// OpenAI chat/completions includes the system message at index 0.
	// Filter out ephemeral <system-reminder> messages (e.g. DateReminderProvider).
	msgs := lastReq.Messages[:0]
	for _, m := range lastReq.Messages {
		if m.Role == "user" && strings.Contains(contentAsString(m.Content), "<system-reminder>") {
			continue
		}
		msgs = append(msgs, m)
	}
	if len(msgs) != 4 {
		t.Fatalf("resumed request messages = %d, want 4 (system, u1, a1, u2)", len(msgs))
	}
	if got := contentAsString(msgs[1].Content); !strings.Contains(got, "turn-one question") {
		t.Errorf("first user message in resumed request = %q, want turn-one question", got)
	}

	// Verify model_change and thinking_level_change entries were persisted.
	tr, err := store.Get("life-001")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	var sawModelChange, sawThinkingChange bool
	for _, e := range tr.Entries {
		if e.Type == session.EntryTypeModelChange && e.ModelChange != nil && e.ModelChange.Model == "mock-model-v2" {
			sawModelChange = true
		}
		if e.Type == session.EntryTypeThinkingLevelChange && e.ThinkingLevelChange != nil && e.ThinkingLevelChange.Level == "high" {
			sawThinkingChange = true
		}
	}
	if !sawModelChange || !sawThinkingChange {
		t.Errorf("override entries missing: modelChange=%v thinkingChange=%v", sawModelChange, sawThinkingChange)
	}

	// Reset starts a new root branch without deleting prior entries.
	entriesBeforeReset := len(tr.Entries)
	resumed.Reset()
	if resumed.LeafID() != "" {
		t.Errorf("LeafID after Reset = %q, want empty", resumed.LeafID())
	}
	if _, err := resumed.Prompt(context.Background(), "fresh root prompt"); err != nil {
		t.Fatalf("Prompt after Reset: %v", err)
	}
	reqs = srv.Requests()
	afterResetReq := reqs[len(reqs)-1]
	afterResetMsgs := afterResetReq.Messages[:0]
	for _, m := range afterResetReq.Messages {
		if m.Role == "user" && strings.Contains(contentAsString(m.Content), "<system-reminder>") {
			continue
		}
		afterResetMsgs = append(afterResetMsgs, m)
	}
	if len(afterResetMsgs) != 2 {
		t.Fatalf("after Reset request messages = %d, want 2 (system + fresh prompt)", len(afterResetMsgs))
	}

	trAfterReset, err := store.Get("life-001")
	if err != nil {
		t.Fatalf("Get after Reset: %v", err)
	}
	if len(trAfterReset.Entries) != entriesBeforeReset+2 {
		t.Errorf("entries after Reset+Prompt = %d, want %d (preserving history)", len(trAfterReset.Entries), entriesBeforeReset+2)
	}
	roots := 0
	for _, e := range trAfterReset.Entries {
		if e.ParentID == "" {
			roots++
		}
	}
	if roots != 2 {
		t.Errorf("root count = %d, want 2 after Reset+Prompt", roots)
	}
}

func TestSessionSwitchLeafSummaryAndFork(t *testing.T) {
	hermetic(t)
	store, err := session.NewFileStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	projDir := t.TempDir()

	srv := newMockLLMServer(t, func(req recordedRequest) mockLLMResponse {
		for _, m := range req.Messages {
			if m.Role == "system" && strings.Contains(contentAsString(m.Content), "context summarization assistant") {
				return mockLLMResponse{Text: "LLM summary of abandoned exploration", InputTokens: 55, OutputTokens: 12}
			}
		}
		last := contentAsString(req.Messages[len(req.Messages)-1].Content)
		return mockLLMResponse{Text: "ans:" + last}
	})

	sess, err := agent.New(newOpenAIMockOptions(srv,
		agent.WithSessionStore(store),
		agent.WithWorkingDir(projDir),
	)...)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer sess.Close()

	if _, err := sess.Prompt(context.Background(), "root prompt"); err != nil {
		t.Fatalf("Prompt 1: %v", err)
	}
	leafAfterT1 := sess.LeafID()

	if _, err := sess.Prompt(context.Background(), "branch A step 2"); err != nil {
		t.Fatalf("Prompt 2: %v", err)
	}
	leafA := sess.LeafID()

	// Switching to unknown leaf must return ErrEntryNotFound.
	if err := sess.SwitchLeaf(context.Background(), "missing-entry"); !errors.Is(err, session.ErrEntryNotFound) {
		t.Fatalf("SwitchLeaf(missing) = %v, want ErrEntryNotFound", err)
	}

	// Plain SwitchLeaf (no summary) must NOT write to disk.
	trBefore, _ := store.Get(sess.ID())
	if err := sess.SwitchLeaf(context.Background(), leafAfterT1); err != nil {
		t.Fatalf("SwitchLeaf plain: %v", err)
	}
	trAfterPlain, _ := store.Get(sess.ID())
	if len(trAfterPlain.Entries) != len(trBefore.Entries) {
		t.Errorf("plain SwitchLeaf wrote to disk: before=%d after=%d", len(trBefore.Entries), len(trAfterPlain.Entries))
	}

	if _, err := sess.Prompt(context.Background(), "branch B step 2"); err != nil {
		t.Fatalf("Prompt 3: %v", err)
	}
	leafB := sess.LeafID()

	// SwitchLeaf with custom WithBranchSummarizer.
	if err := sess.SwitchLeaf(context.Background(), leafA, agent.WithBranchSummarizer(func(_ context.Context, abandoned []session.Entry) (string, error) {
		if len(abandoned) == 0 {
			t.Error("abandoned entries should not be empty")
		}
		return "custom abandoned summary", nil
	})); err != nil {
		t.Fatalf("SwitchLeaf custom summarizer: %v", err)
	}
	customLeaf := sess.LeafID()
	if customLeaf == leafA {
		t.Fatal("SwitchLeaf with custom summarizer should create a new leaf entry")
	}

	// SwitchLeaf with built-in WithBranchSummary (LLM + usage entry).
	if err := sess.SwitchLeaf(context.Background(), leafB, agent.WithBranchSummary()); err != nil {
		t.Fatalf("SwitchLeaf LLM summary: %v", err)
	}
	llmSummaryLeaf := sess.LeafID()

	trSummary, err := store.Get(sess.ID())
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	var sawBranchSummary, sawUsage bool
	for _, e := range trSummary.Entries {
		if e.ID == llmSummaryLeaf && e.Type == session.EntryTypeBranchSummary && e.BranchSummary != nil {
			if e.BranchSummary.Summary == "LLM summary of abandoned exploration" {
				sawBranchSummary = true
			}
		}
		if e.Type == session.EntryTypeUsage && e.Usage != nil && e.Usage.Source == "branch_summary" {
			sawUsage = true
		}
	}
	if !sawBranchSummary || !sawUsage {
		t.Errorf("expected branch_summary (%v) and usage (%v) entries", sawBranchSummary, sawUsage)
	}

	// Next Prompt carries the branch summary in context.
	if _, err := sess.Prompt(context.Background(), "after summary"); err != nil {
		t.Fatalf("Prompt after branch summary: %v", err)
	}
	reqs := srv.Requests()
	lastReq := reqs[len(reqs)-1]
	foundSummaryInContext := false
	for _, m := range lastReq.Messages {
		if strings.Contains(contentAsString(m.Content), "<summary>\nLLM summary of abandoned exploration\n</summary>") {
			foundSummaryInContext = true
		}
	}
	if !foundSummaryInContext {
		t.Errorf("expected <summary> block in next prompt context: %+v", lastReq.Messages)
	}

	// Store.Fork from leafAfterT1 preserves ParentSession and Cwd.
	forkSum, err := store.Fork(sess.ID(), leafAfterT1, session.ForkOptions{})
	if err != nil {
		t.Fatalf("Fork: %v", err)
	}
	if forkSum.ParentSession != sess.ID() {
		t.Errorf("fork ParentSession = %q, want %q", forkSum.ParentSession, sess.ID())
	}
	forkedSess, err := agent.Resume(context.Background(), store, forkSum.ID,
		agent.WithBaseURL(srv.srv.URL),
		agent.WithProtocol("openai"),
		agent.WithAPIKey("test-key"),
		agent.WithoutTools(),
	)
	if err != nil {
		t.Fatalf("Resume forked: %v", err)
	}
	defer forkedSess.Close()
	if forkedSess.WorkingDir() != sess.WorkingDir() {
		t.Errorf("forked WorkingDir = %q, want %q", forkedSess.WorkingDir(), sess.WorkingDir())
	}
}

func TestResumeMissingCwdPolicies(t *testing.T) {
	hermetic(t)
	store, err := session.NewFileStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	srv := newMockLLMServer(t, func(req recordedRequest) mockLLMResponse {
		return mockLLMResponse{Text: "ok"}
	})

	vanishingDir := filepath.Join(t.TempDir(), "vanishing")
	if err := os.MkdirAll(vanishingDir, 0o755); err != nil {
		t.Fatal(err)
	}
	resolvedVanishing, err := filepath.EvalSymlinks(vanishingDir)
	if err != nil {
		resolvedVanishing = vanishingDir
	}

	sess, err := agent.New(newOpenAIMockOptions(srv,
		agent.WithSessionStore(store),
		agent.WithWorkingDir(vanishingDir),
	)...)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	sessID := sess.ID()
	if _, err := sess.Prompt(context.Background(), "hello before delete"); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	_ = sess.Close()

	// Remove the original directory.
	if err := os.RemoveAll(vanishingDir); err != nil {
		t.Fatal(err)
	}

	baseResumeOpts := []agent.Option{
		agent.WithBaseURL(srv.srv.URL),
		agent.WithProtocol("openai"),
		agent.WithAPIKey("test-key"),
		agent.WithoutTools(),
	}

	// 1. Default policy MissingCwdFail fails even if WithWorkingDir is supplied.
	_, failErr := agent.Resume(context.Background(), store, sessID,
		append(baseResumeOpts, agent.WithWorkingDir(t.TempDir()))...,
	)
	if !errors.Is(failErr, session.ErrMissingCwd) {
		t.Fatalf("default MissingCwdFail err = %v, want ErrMissingCwd", failErr)
	}
	var mce *session.MissingCwdError
	if !errors.As(failErr, &mce) || mce.SessionID != sessID || mce.OriginalCwd != resolvedVanishing {
		t.Fatalf("MissingCwdError = %#v, want SessionID=%q OriginalCwd=%q", mce, sessID, resolvedVanishing)
	}

	// 2. MissingCwdContinue resumes under newDir without modifying Header.Cwd.
	newDir := t.TempDir()
	resolvedNewDir, err := filepath.EvalSymlinks(newDir)
	if err != nil {
		resolvedNewDir = newDir
	}
	contSess, err := agent.Resume(context.Background(), store, sessID,
		append(baseResumeOpts,
			agent.WithMissingCwdPolicy(session.MissingCwdContinue),
			agent.WithWorkingDir(newDir),
		)...,
	)
	if err != nil {
		t.Fatalf("MissingCwdContinue err: %v", err)
	}
	if contSess.ID() != sessID {
		t.Errorf("MissingCwdContinue ID = %q, want %q", contSess.ID(), sessID)
	}
	if contSess.WorkingDir() != resolvedNewDir {
		t.Errorf("MissingCwdContinue WorkingDir = %q, want %q", contSess.WorkingDir(), resolvedNewDir)
	}
	_ = contSess.Close()
	trOrig, _ := store.Get(sessID)
	if trOrig.Header.Cwd != resolvedVanishing {
		t.Errorf("MissingCwdContinue mutated Header.Cwd to %q, want %q", trOrig.Header.Cwd, resolvedVanishing)
	}

	// 3. MissingCwdFork forks to a new session with Header.Cwd == newDir and ParentSession == sessID.
	forkDir := t.TempDir()
	resolvedForkDir, err := filepath.EvalSymlinks(forkDir)
	if err != nil {
		resolvedForkDir = forkDir
	}
	forkSess, err := agent.Resume(context.Background(), store, sessID,
		append(baseResumeOpts,
			agent.WithMissingCwdPolicy(session.MissingCwdFork),
			agent.WithWorkingDir(forkDir),
		)...,
	)
	if err != nil {
		t.Fatalf("MissingCwdFork err: %v", err)
	}
	defer forkSess.Close()
	if forkSess.ID() == sessID || forkSess.ID() == "" {
		t.Fatalf("MissingCwdFork should create new session ID, got %q", forkSess.ID())
	}
	if forkSess.WorkingDir() != resolvedForkDir {
		t.Errorf("MissingCwdFork WorkingDir = %q, want %q", forkSess.WorkingDir(), resolvedForkDir)
	}
	forkTr, err := store.Get(forkSess.ID())
	if err != nil {
		t.Fatalf("Get forked: %v", err)
	}
	if forkTr.Header.ParentSession != sessID || forkTr.Header.Cwd != resolvedForkDir {
		t.Errorf("forked header = %+v, want ParentSession=%q Cwd=%q", forkTr.Header, sessID, resolvedForkDir)
	}
	if !strings.Contains(forkTr.Header.SystemPrompt, resolvedForkDir) || strings.Contains(forkTr.Header.SystemPrompt, resolvedVanishing) {
		t.Errorf("MissingCwdFork Header.SystemPrompt not updated to %q: %q", resolvedForkDir, forkTr.Header.SystemPrompt)
	}

	// Re-resuming the forked session directly (without WithWorkingDir) must keep using forkDir in its system prompt.
	reResumedFork, err := agent.Resume(context.Background(), store, forkSess.ID(), baseResumeOpts...)
	if err != nil {
		t.Fatalf("re-resume fork: %v", err)
	}
	defer reResumedFork.Close()
	if _, err := reResumedFork.Prompt(context.Background(), "on re-resumed fork"); err != nil {
		t.Fatal(err)
	}
	reqs := srv.Requests()
	lastForkSys := contentAsString(reqs[len(reqs)-1].Messages[0].Content)
	if !strings.Contains(lastForkSys, resolvedForkDir) || strings.Contains(lastForkSys, resolvedVanishing) {
		t.Errorf("re-resumed fork system prompt used stale directory: %q", lastForkSys)
	}
}

func TestAutoCompactionNonDestructivePreservesTreeAndResumesCleanly(t *testing.T) {
	hermetic(t)
	store, err := session.NewFileStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	projDir := t.TempDir()

	bigPayload := strings.Repeat("alpha-beta-gamma-delta-", 1500) // ~34.5k chars (~8.6k tokens) per message
	srv := newMockLLMServer(t, func(req recordedRequest) mockLLMResponse {
		for _, m := range req.Messages {
			if m.Role == "system" && strings.Contains(contentAsString(m.Content), "context summarization assistant") {
				return mockLLMResponse{Text: "COMPACT_SUMMARY_V4", InputTokens: 100, OutputTokens: 30}
			}
		}
		return mockLLMResponse{Text: bigPayload, InputTokens: 12000, OutputTokens: 1000}
	})

	sess, err := agent.New(newOpenAIMockOptions(srv,
		agent.WithSessionStore(store),
		agent.WithWorkingDir(projDir),
		agent.WithContextWindow(25000), // EffectiveThreshold = 25000 - 16384 = 8616 tokens
	)...)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if _, err := sess.Prompt(context.Background(), "turn1-"+bigPayload); err != nil {
		t.Fatalf("Prompt 1: %v", err)
	}
	branchPoint := sess.LeafID()

	// Create an alternate side branch off turn1 before compacting main branch.
	if _, err := sess.Prompt(context.Background(), "side-branch-message"); err != nil {
		t.Fatalf("side branch Prompt: %v", err)
	}
	sideLeaf := sess.LeafID()

	// Switch back to turn1 leaf and continue with enough tokens to trigger compaction.
	if err := sess.SwitchLeaf(context.Background(), branchPoint); err != nil {
		t.Fatalf("SwitchLeaf(branchPoint): %v", err)
	}
	if _, err := sess.Prompt(context.Background(), "turn2-"+bigPayload); err != nil {
		t.Fatalf("Prompt 2: %v", err)
	}
	if _, err := sess.Prompt(context.Background(), "turn3-final"); err != nil {
		t.Fatalf("Prompt 3: %v", err)
	}
	sessID := sess.ID()
	_ = sess.Close()

	tr, err := store.Get(sessID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	var compEntry *session.Entry
	var sawSideLeaf bool
	for i := range tr.Entries {
		e := &tr.Entries[i]
		if e.ID == sideLeaf {
			sawSideLeaf = true
		}
		if e.Type == session.EntryTypeCompaction {
			compEntry = e
		}
	}
	if !sawSideLeaf {
		t.Error("side branch entry was lost after compaction")
	}
	if compEntry == nil || compEntry.Compaction == nil {
		t.Fatalf("expected EntryTypeCompaction on disk, got %d entries", len(tr.Entries))
	}
	if !strings.Contains(compEntry.Compaction.Summary, "COMPACT_SUMMARY_V4") {
		t.Errorf("compaction summary = %q, want COMPACT_SUMMARY_V4", compEntry.Compaction.Summary)
	}
	if compEntry.Compaction.FirstKeptEntryID == "" {
		t.Error("compaction FirstKeptEntryID must not be empty")
	}

	// Verify compaction checkpoint + kept entries + new turn match on Resume.
	res, err := store.ResolveBranch(sessID, "")
	if err != nil {
		t.Fatalf("ResolveBranch: %v", err)
	}
	if len(res.ContextEntries) == 0 || res.ContextEntries[0].Type != session.EntryTypeCompaction {
		t.Fatalf("resumed ContextEntries[0] = %#v, want EntryTypeCompaction", res.ContextEntries)
	}

	resumed, err := agent.Resume(context.Background(), store, sessID,
		agent.WithBaseURL(srv.srv.URL),
		agent.WithProtocol("openai"),
		agent.WithAPIKey("test-key"),
		agent.WithoutTools(),
		agent.WithContextWindow(0),
	)
	if err != nil {
		t.Fatalf("Resume compacted session: %v", err)
	}
	defer resumed.Close()

	if _, err := resumed.Prompt(context.Background(), "turn4-after-resume"); err != nil {
		t.Fatalf("Prompt after resume: %v", err)
	}
	reqs := srv.Requests()
	lastReq := reqs[len(reqs)-1]
	if len(lastReq.Messages) < 3 {
		t.Fatalf("expected system + compacted summary + recent messages + turn4, got %d", len(lastReq.Messages))
	}
	if !strings.Contains(contentAsString(lastReq.Messages[1].Content), "COMPACT_SUMMARY_V4") {
		t.Errorf("first context message after resume = %q, want COMPACT_SUMMARY_V4", contentAsString(lastReq.Messages[1].Content))
	}
	// Verify compaction.FirstKeptEntryID points to an actual prior entry in the file.
	foundKept := false
	for _, e := range tr.Entries {
		if e.ID == compEntry.Compaction.FirstKeptEntryID {
			foundKept = true
			break
		}
	}
	if !foundKept {
		t.Errorf("compaction FirstKeptEntryID %q not found in session entries", compEntry.Compaction.FirstKeptEntryID)
	}
}

func TestResumeWithLeafIDAndPartialCancelPersistence(t *testing.T) {
	hermetic(t)
	store, err := session.NewFileStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	srv := newMockLLMServer(t, func(req recordedRequest) mockLLMResponse {
		return mockLLMResponse{Text: "ok"}
	})
	sess, err := agent.New(newOpenAIMockOptions(srv,
		agent.WithSessionStore(store),
		agent.WithWorkingDir(t.TempDir()),
	)...)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sess.Prompt(context.Background(), "turn1"); err != nil {
		t.Fatal(err)
	}
	leaf1 := sess.LeafID()
	if _, err := sess.Prompt(context.Background(), "turn2"); err != nil {
		t.Fatal(err)
	}
	sessID := sess.ID()
	_ = sess.Close()

	// Resume explicitly at leaf1 using WithLeafID.
	resumed, err := agent.Resume(context.Background(), store, sessID,
		agent.WithBaseURL(srv.srv.URL),
		agent.WithProtocol("openai"),
		agent.WithAPIKey("test-key"),
		agent.WithoutTools(),
		agent.WithLeafID(leaf1),
	)
	if err != nil {
		t.Fatalf("Resume(WithLeafID): %v", err)
	}
	defer resumed.Close()
	if resumed.LeafID() != leaf1 {
		t.Fatalf("resumed LeafID = %q, want %q", resumed.LeafID(), leaf1)
	}

	// Cancel context mid-Prompt after user message is committed; partial persistence still keeps user turn on disk.
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _ = resumed.Prompt(cancelCtx, "cancelled turn")

	tr, err := store.Get(sessID)
	if err != nil {
		t.Fatal(err)
	}
	sawCancelledPrompt := false
	for _, e := range tr.Entries {
		if e.Type == session.EntryTypeMessage && e.Message != nil && strings.Contains(e.Message.Text(), "cancelled turn") {
			sawCancelledPrompt = true
		}
	}
	if !sawCancelledPrompt {
		t.Error("cancelled turn prompt should be persisted on disk")
	}
}

func TestResumeMissingCwdForkNoOrphanOnValidationError(t *testing.T) {
	hermetic(t)
	store, err := session.NewFileStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	srv := newMockLLMServer(t, func(req recordedRequest) mockLLMResponse {
		return mockLLMResponse{Text: "ok"}
	})
	goneDir := filepath.Join(t.TempDir(), "gone")
	if err := os.MkdirAll(goneDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sess, err := agent.New(newOpenAIMockOptions(srv,
		agent.WithSessionStore(store),
		agent.WithWorkingDir(goneDir),
	)...)
	if err != nil {
		t.Fatal(err)
	}
	sessID := sess.ID()
	_ = sess.Close()
	if err := os.RemoveAll(goneDir); err != nil {
		t.Fatal(err)
	}

	// Resume with MissingCwdFork + invalid thinking level must fail WITHOUT creating an orphan fork.
	_, rErr := agent.Resume(context.Background(), store, sessID,
		agent.WithMissingCwdPolicy(session.MissingCwdFork),
		agent.WithWorkingDir(t.TempDir()),
		agent.WithThinkingLevel("bogus-level"),
	)
	if rErr == nil {
		t.Fatal("expected Resume to fail on invalid thinking level")
	}
	all, err := store.List(session.ListFilter{IncludeAll: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 1 || all[0].ID != sessID {
		t.Fatalf("store.List after failed MissingCwdFork = %+v, want only original %q (no orphan fork)", all, sessID)
	}
}

func TestResumeRebuildsSystemPromptAndAgentsOnWorkingDirChange(t *testing.T) {
	hermetic(t)
	store, err := session.NewFileStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	oldDir := t.TempDir()
	newDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(oldDir, "AGENTS.md"), []byte("OLD_AGENTS_MARKER"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(newDir, "AGENTS.md"), []byte("NEW_AGENTS_MARKER"), 0o600); err != nil {
		t.Fatal(err)
	}
	resolvedNewDir, err := filepath.EvalSymlinks(newDir)
	if err != nil {
		resolvedNewDir = newDir
	}

	srv := newMockLLMServer(t, func(req recordedRequest) mockLLMResponse {
		return mockLLMResponse{Text: "ok"}
	})
	sess, err := agent.New(newOpenAIMockOptions(srv,
		agent.WithSessionStore(store),
		agent.WithWorkingDir(oldDir),
		agent.WithSystemPrompt("custom-base-persona"),
	)...)
	if err != nil {
		t.Fatal(err)
	}
	sessID := sess.ID()
	if _, err := sess.Prompt(context.Background(), "hello"); err != nil {
		t.Fatal(err)
	}
	_ = sess.Close()

	// Resume pointing at newDir: SystemPrompt must rebuild Environment + AGENTS.md for newDir while keeping custom-base-persona.
	resumed, err := agent.Resume(context.Background(), store, sessID,
		agent.WithBaseURL(srv.srv.URL),
		agent.WithProtocol("openai"),
		agent.WithAPIKey("test-key"),
		agent.WithoutTools(),
		agent.WithWorkingDir(newDir),
	)
	if err != nil {
		t.Fatalf("Resume(WithWorkingDir): %v", err)
	}
	defer resumed.Close()

	if _, err := resumed.Prompt(context.Background(), "after cwd switch"); err != nil {
		t.Fatal(err)
	}
	reqs := srv.Requests()
	lastReq := reqs[len(reqs)-1]
	sysPrompt := contentAsString(lastReq.Messages[0].Content)
	if !strings.Contains(sysPrompt, "custom-base-persona") {
		t.Errorf("rebuilt SystemPrompt lost custom base instruction: %q", sysPrompt)
	}
	if !strings.Contains(sysPrompt, resolvedNewDir) || !strings.Contains(sysPrompt, "NEW_AGENTS_MARKER") {
		t.Errorf("rebuilt SystemPrompt missing new WorkingDir/AGENTS.md: %q", sysPrompt)
	}
	if strings.Contains(sysPrompt, "OLD_AGENTS_MARKER") {
		t.Errorf("rebuilt SystemPrompt leaked old AGENTS.md: %q", sysPrompt)
	}
}

func TestSessionExportFormatsAndRedaction(t *testing.T) {
	hermetic(t)
	store, err := session.NewFileStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	secret := "sk-test1234567890abcdef1234"
	srv := newMockLLMServer(t, func(req recordedRequest) mockLLMResponse {
		return mockLLMResponse{Text: "echoed secret: " + secret}
	})

	sess, err := agent.New(newOpenAIMockOptions(srv,
		agent.WithSessionStore(store),
		agent.WithWorkingDir(t.TempDir()),
	)...)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := sess.Prompt(context.Background(), "first branch"); err != nil {
		t.Fatal(err)
	}
	rootLeaf := sess.LeafID()
	if _, err := sess.Prompt(context.Background(), "secret is "+secret); err != nil {
		t.Fatal(err)
	}
	fullLeaf := sess.LeafID()
	sessID := sess.ID()
	_ = sess.Close()

	// Markdown export with Redact: true strips secrets.
	var mdBuf bytes.Buffer
	if err := store.Export(sessID, &mdBuf, session.ExportOptions{Format: session.FormatMarkdown, Redact: true}); err != nil {
		t.Fatalf("Export Markdown: %v", err)
	}
	if strings.Contains(mdBuf.String(), secret) {
		t.Error("redacted Markdown export leaked secret")
	}

	// JSON export scoped to rootLeaf excludes turn 2.
	var jsonBuf bytes.Buffer
	if err := store.Export(sessID, &jsonBuf, session.ExportOptions{Format: session.FormatJSON, Redact: true, LeafID: rootLeaf}); err != nil {
		t.Fatalf("Export JSON: %v", err)
	}
	if strings.Contains(jsonBuf.String(), secret) {
		t.Error("LeafID-scoped JSON export included second turn")
	}

	// JSONL export preserves full tree losslessly.
	var jsonlBuf bytes.Buffer
	if err := store.Export(sessID, &jsonlBuf, session.ExportOptions{Format: session.FormatJSONL}); err != nil {
		t.Fatalf("Export JSONL: %v", err)
	}
	if _, entries, err := session.ReadJSONL(&jsonlBuf); err != nil || len(entries) != 4 {
		t.Fatalf("ReadJSONL entries = %d, err = %v", len(entries), err)
	}

	// HTML export renders valid document.
	var htmlBuf bytes.Buffer
	if err := store.Export(sessID, &htmlBuf, session.ExportOptions{Format: session.FormatHTML, Redact: true, LeafID: fullLeaf}); err != nil {
		t.Fatalf("Export HTML: %v", err)
	}
	if !strings.Contains(htmlBuf.String(), "<html") {
		t.Error("HTML export missing <html>")
	}
}

func TestConcurrentSessionsAcrossGoroutines(t *testing.T) {
	hermetic(t)
	store, err := session.NewFileStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	projDir := t.TempDir()
	srv := newMockLLMServer(t, func(req recordedRequest) mockLLMResponse {
		return mockLLMResponse{Text: "ok"}
	})

	const workers = 6
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			sess, err := agent.New(newOpenAIMockOptions(srv,
				agent.WithSessionStore(store),
				agent.WithWorkingDir(projDir),
			)...)
			if err != nil {
				errs <- err
				return
			}
			defer sess.Close()
			if _, err := sess.Prompt(context.Background(), fmt.Sprintf("worker-%d", idx)); err != nil {
				errs <- err
				return
			}
			if idx%2 == 0 {
				if _, err := store.Fork(sess.ID(), sess.LeafID(), session.ForkOptions{}); err != nil {
					errs <- err
					return
				}
			}
			if _, err := store.List(session.ListFilter{Cwd: projDir}); err != nil {
				errs <- err
				return
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("concurrent worker error: %v", err)
	}

	all, err := store.List(session.ListFilter{IncludeAll: true})
	if err != nil {
		t.Fatalf("final List: %v", err)
	}
	if len(all) != workers+workers/2 {
		t.Errorf("total sessions = %d, want %d", len(all), workers+workers/2)
	}
}

func TestResetAlignsRuntimeModelWithDiskAfterBranchModelChange(t *testing.T) {
	hermetic(t)
	store, err := session.NewFileStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	projDir := t.TempDir()
	srv := newMockLLMServer(t, func(req recordedRequest) mockLLMResponse {
		return mockLLMResponse{Text: "ack"}
	})

	sess, err := agent.New(newOpenAIMockOptions(srv,
		agent.WithSessionStore(store),
		agent.WithWorkingDir(projDir),
		agent.WithModel("gpt-4o-mini"),
	)...)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := sess.Prompt(context.Background(), "turn 1"); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	appended, err := store.Append(sess.ID(),
		session.Entry{
			ID:          "mc-branch",
			ParentID:    sess.LeafID(),
			Timestamp:   now,
			Type:        session.EntryTypeModelChange,
			ModelChange: &session.ModelChangeData{Model: "o3"},
		},
		session.Entry{
			ID:                  "tc-branch",
			ParentID:            "mc-branch",
			Timestamp:           now.Add(time.Second),
			Type:                session.EntryTypeThinkingLevelChange,
			ThinkingLevelChange: &session.ThinkingLevelChangeData{Level: "high"},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.SwitchLeaf(context.Background(), appended[1].ID); err != nil {
		t.Fatalf("SwitchLeaf: %v", err)
	}
	if sess.Model() != "o3" {
		t.Fatalf("Model after SwitchLeaf = %q, want o3", sess.Model())
	}

	// Reset returns to root and must restore header's gpt-4o-mini so subsequent Prompt and Resume agree.
	sess.Reset()
	if sess.Model() != "gpt-4o-mini" {
		t.Fatalf("Model after Reset = %q, want gpt-4o-mini", sess.Model())
	}
	if _, err := sess.Prompt(context.Background(), "fresh root after reset"); err != nil {
		t.Fatal(err)
	}
	sessID := sess.ID()
	_ = sess.Close()

	reqs := srv.Requests()
	if gotModel := reqs[len(reqs)-1].Model; gotModel != "gpt-4o-mini" {
		t.Errorf("Prompt after Reset sent model = %q, want gpt-4o-mini", gotModel)
	}

	resumed, err := agent.Resume(context.Background(), store, sessID,
		agent.WithBaseURL(srv.srv.URL),
		agent.WithProtocol("openai"),
		agent.WithAPIKey("test-key"),
		agent.WithoutTools(),
	)
	if err != nil {
		t.Fatalf("Resume after Reset: %v", err)
	}
	defer resumed.Close()
	if resumed.Model() != "gpt-4o-mini" {
		t.Errorf("Resumed Model = %q, want gpt-4o-mini", resumed.Model())
	}
}

func TestResumeForkToolScope(t *testing.T) {
	for _, storage := range []string{"memory", "file"} {
		for _, tool := range []string{"", "read"} {
			t.Run(storage+"/"+tool, func(t *testing.T) {
				var store session.Store = session.NewMemoryStore()
				if storage == "file" {
					disk, err := session.NewFileStore(t.TempDir())
					if err != nil {
						t.Fatal(err)
					}
					store = disk
				}
				opt := agent.WithoutTools()
				if tool != "" {
					opt = agent.WithTools(tool)
				}
				old := filepath.Join(t.TempDir(), "original")
				if err := os.Mkdir(old, 0700); err != nil {
					t.Fatal(err)
				}
				original, err := agent.New(agent.WithWorkingDir(old), agent.WithModel("gpt-4o"), agent.WithAPIKey("test"), agent.WithSessionStore(store), agent.WithSessionID("source"), opt)
				if err != nil {
					t.Fatal(err)
				}
				if err := original.Close(); err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(old); err != nil {
					t.Fatal(err)
				}
				check := func(s *agent.Session) {
					t.Helper()
					if got := strings.Join(s.ToolNames(), ","); got != tool {
						t.Fatalf("tools = %q want %q", got, tool)
					}
				}
				fork, err := agent.Resume(t.Context(), store, "source", agent.WithAPIKey("test"), agent.WithWorkingDir(t.TempDir()), agent.WithMissingCwdPolicy(session.MissingCwdFork))
				if err != nil {
					t.Fatal(err)
				}
				check(fork)
				id := fork.ID()
				if id == "source" {
					t.Fatal("expected auto fork")
				}
				if err := fork.Close(); err != nil {
					t.Fatal(err)
				}
				resumed, err := agent.Resume(t.Context(), store, id, agent.WithAPIKey("test"))
				if err != nil {
					t.Fatal(err)
				}
				defer resumed.Close()
				check(resumed)
			})
		}
	}
}
