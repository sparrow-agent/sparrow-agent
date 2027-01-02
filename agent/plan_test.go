package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	internalplan "github.com/sparrow-agent/sparrow-agent/internal/plan"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
	"github.com/sparrow-agent/sparrow-agent/session"
)

func TestPlanReadOnlyHardBoundaryAndRestore(t *testing.T) {
	dir := t.TempDir()
	sampleFile := filepath.Join(dir, "hello.txt")
	if err := os.WriteFile(sampleFile, []byte("hello plan"), 0o644); err != nil {
		t.Fatal(err)
	}

	var customExecuted atomic.Int32
	customTool := Tool{
		Name:        "custom_mutate",
		Description: "custom tool",
		Schema:      json.RawMessage(`{"type":"object"}`),
		Execute: func(_ context.Context, _ ToolCall, _ func(ToolResult)) (ToolResult, error) {
			customExecuted.Add(1)
			return ToolResult{Content: []ToolResultContent{{Type: ToolResultContentText, Text: "mutated"}}}, nil
		},
	}

	store := session.NewMemoryStore()
	s := newReminderTestSession(t,
		WithWorkingDir(dir),
		WithSessionStore(store),
		WithCustomTools(customTool),
		WithPlan(),
	)
	origTools := s.ToolNames()

	var (
		step             int
		sawReminder      bool
		sawToolNames     []string
		hookCheckedRead  atomic.Bool
		hookSawBashInReg atomic.Bool
		followUpRan      atomic.Bool
	)
	s.hooks = append(s.hooks, Hooks{
		OnToolCall: func(_ context.Context, ev *ToolCallEvent) (*ToolCallDecision, error) {
			if ev.ToolName == "read" {
				hookCheckedRead.Store(true)
				if _, ok := s.currentBatchRegistry().Get("bash"); ok {
					hookSawBashInReg.Store(true)
				}
				return &ToolCallDecision{UpdatedArgs: ev.Arguments}, nil
			}
			return nil, nil
		},
	})
	s.installHooksAndApproval()

	s.runCfg.Stream = func(ctx context.Context, model string, llmCtx provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		step++
		for _, m := range llmCtx.Messages {
			if strings.Contains(planTestMsgText(m), internalplan.ReadOnlyInstruction) {
				sawReminder = true
			}
		}
		if step == 1 {
			for _, tl := range llmCtx.Tools {
				sawToolNames = append(sawToolNames, tl.Name())
			}
			if err := s.FollowUp(context.Background(), "must not run in plan mode"); err != nil {
				t.Errorf("FollowUp during plan run: %v", err)
			}
			return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
				Content: agentcore.ContentList{
					agentcore.ToolCallContent{ID: "c-read", Name: "read", Arguments: mustRawJSON(t, map[string]any{"path": "hello.txt"})},
					agentcore.ToolCallContent{ID: "c-bash", Name: "bash", Arguments: mustRawJSON(t, map[string]any{"command": "touch pwned"})},
					agentcore.ToolCallContent{ID: "c-write", Name: "write", Arguments: mustRawJSON(t, map[string]any{"path": "pwned.txt", "content": "x"})},
					agentcore.ToolCallContent{ID: "c-edit", Name: "edit", Arguments: mustRawJSON(t, map[string]any{"path": "hello.txt", "old_text": "hello", "new_text": "bye"})},
					agentcore.ToolCallContent{ID: "c-sched", Name: "schedule_create", Arguments: mustRawJSON(t, map[string]any{"prompt": "hi", "delay_seconds": 10})},
					agentcore.ToolCallContent{ID: "c-custom", Name: "custom_mutate", Arguments: json.RawMessage(`{}`)},
				},
				StopReason: agentcore.StopReasonToolUse,
			})
		}
		if step == 2 {
			// Verify every forbidden call returned an error tool result.
			resByID := make(map[string]agentcore.ToolResultMessage)
			for _, m := range llmCtx.Messages {
				if tr, ok := m.(agentcore.ToolResultMessage); ok {
					resByID[tr.ToolCallID] = tr
				}
			}
			if resByID["c-read"].IsError || !strings.Contains(agentcore.ContentToText(resByID["c-read"].Content), "hello plan") {
				t.Errorf("read tool failed in plan mode: %+v", resByID["c-read"])
			}
			for _, deniedID := range []string{"c-bash", "c-write", "c-edit", "c-sched", "c-custom"} {
				if tr, ok := resByID[deniedID]; !ok || !tr.IsError {
					t.Errorf("denied tool %s must error in plan mode, got %+v", deniedID, tr)
				}
			}
			return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
				Content: agentcore.ContentList{agentcore.NewTextContent("Final read-only plan")},
			})
		}
		followUpRan.Store(true)
		return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
			Content: agentcore.ContentList{agentcore.NewTextContent("unexpected follow-up")},
		})
	}

	reply, err := s.RequestPlan(context.Background(), "inspect repo")
	if err != nil {
		t.Fatalf("RequestPlan: %v", err)
	}
	if reply != "Final read-only plan" {
		t.Fatalf("reply = %q", reply)
	}
	if !sawReminder {
		t.Fatal("expected ephemeral ReadOnlyInstruction reminder in outbound LLM context")
	}
	if followUpRan.Load() {
		t.Fatal("follow-up queue must not auto-continue in Plan mode")
	}
	if customExecuted.Load() != 0 {
		t.Fatal("custom tool must not execute in Plan mode")
	}
	if !hookCheckedRead.Load() || hookSawBashInReg.Load() {
		t.Fatalf("hook registry check failed: checked=%v sawBash=%v", hookCheckedRead.Load(), hookSawBashInReg.Load())
	}
	for _, banned := range []string{"bash", "write", "edit", "schedule_create", "custom_mutate"} {
		if slices.Contains(sawToolNames, banned) {
			t.Fatalf("Plan mode exposed forbidden tool %q in %v", banned, sawToolNames)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "pwned.txt")); !os.IsNotExist(err) {
		t.Fatalf("pwned.txt must not exist, stat err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "pwned")); !os.IsNotExist(err) {
		t.Fatalf("pwned must not exist, stat err=%v", err)
	}

	// Reminder must never be persisted into Messages.
	for _, m := range s.agentCtx.Messages {
		if strings.Contains(planTestMsgText(m), internalplan.ReadOnlyInstruction) {
			t.Fatal("ReadOnlyInstruction must not be persisted in session messages")
		}
	}

	// Exiting Plan mode restores original tools without writing sparrow.tool_set.
	if err := s.SetCollaborationMode(context.Background(), ModeDefault); err != nil {
		t.Fatalf("SetCollaborationMode(default): %v", err)
	}
	if !slices.Equal(s.ToolNames(), origTools) {
		t.Fatalf("ToolNames after exit = %v, want %v", s.ToolNames(), origTools)
	}
	if !slices.Equal(toolNamesFromAgentTools(s.agentCtx.Tools), origTools) {
		t.Fatalf("agentCtx.Tools after exit = %v, want %v", toolNamesFromAgentTools(s.agentCtx.Tools), origTools)
	}
	if tr, err := store.Get(s.ID()); err == nil {
		for _, e := range tr.Entries {
			if e.Type == session.EntryTypeCustom && e.Custom != nil && e.Custom.CustomType == session.ToolSetCustomType {
				t.Fatalf("unexpected %s entry persisted", session.ToolSetCustomType)
			}
		}
	}
}

func planTestMsgText(m agentcore.Message) string {
	switch msg := m.(type) {
	case agentcore.UserMessage:
		return agentcore.ContentToText(msg.Content)
	case agentcore.AssistantMessage:
		return agentcore.ContentToText(msg.Content)
	case agentcore.ToolResultMessage:
		return agentcore.ContentToText(msg.Content)
	default:
		return ""
	}
}

func toolNamesFromAgentTools(tools []agentcore.AgentTool) []string {
	out := make([]string, len(tools))
	for i, t := range tools {
		out[i] = t.Name()
	}
	return out
}

func TestPlanRespectsExplicitBoundariesAndProfileFallback(t *testing.T) {
	dir := t.TempDir()

	captureTools := func(t *testing.T, opts ...Option) []string {
		t.Helper()
		s := newReminderTestSession(t, append([]Option{WithWorkingDir(dir), WithPlan()}, opts...)...)
		var seen []string
		s.runCfg.Stream = func(ctx context.Context, model string, llmCtx provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
			for _, tl := range llmCtx.Tools {
				seen = append(seen, tl.Name())
			}
			return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
				Content: agentcore.ContentList{agentcore.NewTextContent("plan")},
			})
		}
		if _, err := s.RequestPlan(context.Background(), "check"); err != nil {
			t.Fatalf("RequestPlan: %v", err)
		}
		return seen
	}

	t.Run("explicit disallowed read stays excluded", func(t *testing.T) {
		seen := captureTools(t, WithDisallowedTools("read"))
		if slices.Contains(seen, "read") {
			t.Fatalf("WithDisallowedTools(read) violated: %v", seen)
		}
		if !slices.Contains(seen, "grep") {
			t.Fatalf("expected grep to remain available: %v", seen)
		}
	})

	t.Run("explicit allowlist bash-only is not widened", func(t *testing.T) {
		seen := captureTools(t, WithTools("bash"))
		if len(seen) != 0 {
			t.Fatalf("explicit WithTools(bash) must not widen in Plan mode, got %v", seen)
		}
	})

	t.Run("WithoutTools is not widened", func(t *testing.T) {
		seen := captureTools(t, WithoutTools())
		if len(seen) != 0 {
			t.Fatalf("WithoutTools must not widen in Plan mode, got %v", seen)
		}
	})

	t.Run("tool profile bash-only gets read-only fallback honoring deny", func(t *testing.T) {
		seen := captureTools(t, WithToolProfile("bash-only"), WithDisallowedTools("read"))
		if slices.Contains(seen, "read") {
			t.Fatalf("denied read must stay excluded from profile fallback: %v", seen)
		}
		if !slices.Contains(seen, "grep") || !slices.Contains(seen, "find") {
			t.Fatalf("expected fallback grep/find under bash-only profile: %v", seen)
		}
	})
}

func TestPlanDraftStaleProtection(t *testing.T) {
	store := session.NewMemoryStore()
	s := newReminderTestSession(t, WithSessionStore(store), WithPlan())

	var (
		mu       sync.Mutex
		draftEvs []PlanDraftUpdatedEvent
	)
	unsub := s.Subscribe(func(ev Event) {
		if de, ok := ev.(PlanDraftUpdatedEvent); ok {
			mu.Lock()
			draftEvs = append(draftEvs, de)
			mu.Unlock()
		}
	})
	defer unsub()

	mode := "ok-v1"
	s.runCfg.Stream = func(ctx context.Context, model string, _ provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		switch mode {
		case "ok-v1":
			return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
				Content: agentcore.ContentList{agentcore.NewTextContent("draft v1")},
			})
		case "abort":
			stream := provider.NewAssistantMessageEventStream(2)
			go func() {
				<-ctx.Done()
				msg := agentcore.AssistantMessage{
					RoleField:  agentcore.RoleAssistant,
					Model:      model,
					Content:    agentcore.ContentList{agentcore.NewTextContent("aborted partial")},
					StopReason: agentcore.StopReasonAborted,
				}
				_ = stream.Emit(context.Background(), provider.StreamDoneEvent{Message: msg})
				stream.SetResult(msg)
				stream.Close()
			}()
			go func() {
				time.Sleep(15 * time.Millisecond)
				s.Abort()
			}()
			return stream, nil
		case "error":
			return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
				Content:      agentcore.ContentList{agentcore.NewTextContent("error partial")},
				StopReason:   agentcore.StopReasonError,
				ErrorMessage: "boom",
			})
		case "length":
			return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
				Content:    agentcore.ContentList{agentcore.NewTextContent("truncated partial")},
				StopReason: agentcore.StopReasonLength,
			})
		default:
			return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
				Content: agentcore.ContentList{agentcore.NewTextContent("draft v2")},
			})
		}
	}

	if _, err := s.RequestPlan(context.Background(), "initial"); err != nil {
		t.Fatalf("v1 RequestPlan: %v", err)
	}
	if st := s.PlanState(); st.Draft != "draft v1" || st.DraftStale {
		t.Fatalf("after v1: %+v", st)
	}

	for _, tc := range []struct {
		mode    string
		wantErr bool
	}{
		{"abort", true},
		{"error", true},
		{"length", false},
	} {
		mode = tc.mode
		_, err := s.RequestPlan(context.Background(), "revise-"+tc.mode)
		if tc.wantErr && err == nil {
			t.Fatalf("%s: expected error", tc.mode)
		}
		if !tc.wantErr && err != nil {
			t.Fatalf("%s: unexpected error: %v", tc.mode, err)
		}
		if st := s.PlanState(); st.Draft != "draft v1" || !st.DraftStale {
			t.Fatalf("%s: expected retained stale v1 draft, got %+v", tc.mode, st)
		}
	}

	mode = "ok-v2"
	if _, err := s.RequestPlan(context.Background(), "revise-ok"); err != nil {
		t.Fatalf("v2 RequestPlan: %v", err)
	}
	if st := s.PlanState(); st.Draft != "draft v2" || st.DraftStale {
		t.Fatalf("after v2: %+v", st)
	}

	mu.Lock()
	defer mu.Unlock()
	// v1 (fresh) -> abort (stale) -> v2 (fresh)
	if len(draftEvs) != 3 {
		t.Fatalf("got %d PlanDraftUpdatedEvents (%+v), want 3", len(draftEvs), draftEvs)
	}
	if draftEvs[0] != (PlanDraftUpdatedEvent{Draft: "draft v1", Stale: false}) ||
		draftEvs[1] != (PlanDraftUpdatedEvent{Draft: "draft v1", Stale: true}) ||
		draftEvs[2] != (PlanDraftUpdatedEvent{Draft: "draft v2", Stale: false}) {
		t.Fatalf("unexpected draft events: %+v", draftEvs)
	}
}

func TestPlanSwitchLeafAndReset(t *testing.T) {
	store := session.NewMemoryStore()
	s := newReminderTestSession(t, WithSessionStore(store))

	s.runCfg.Stream = func(ctx context.Context, model string, _ provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
			Content: agentcore.ContentList{agentcore.NewTextContent("branch plan")},
		})
	}

	if err := s.AppendUsage(UsageRecord{Source: "test", InputTokens: 1}); err != nil {
		t.Fatal(err)
	}
	defaultLeaf := s.LeafID()

	if _, err := s.RequestPlan(context.Background(), "plan branch"); err != nil {
		t.Fatal(err)
	}
	planLeaf := s.LeafID()
	if st := s.PlanState(); st.Mode != ModePlan || st.Draft != "branch plan" {
		t.Fatalf("on plan branch: %+v", st)
	}

	// Switch to default branch.
	if err := s.SwitchLeaf(context.Background(), defaultLeaf); err != nil {
		t.Fatalf("SwitchLeaf(default): %v", err)
	}
	if st := s.PlanState(); st.Mode != ModeDefault || st.Draft != "" || st.DraftStale {
		t.Fatalf("after SwitchLeaf(default): %+v", st)
	}

	// Switch back to plan branch.
	if err := s.SwitchLeaf(context.Background(), planLeaf); err != nil {
		t.Fatalf("SwitchLeaf(plan): %v", err)
	}
	if st := s.PlanState(); st.Mode != ModePlan || st.Draft != "branch plan" {
		t.Fatalf("after SwitchLeaf(plan): %+v", st)
	}

	// Reset clears draft and returns to ModeDefault.
	var modeEvs []CollaborationModeChangedEvent
	unsub := s.Subscribe(func(ev Event) {
		if me, ok := ev.(CollaborationModeChangedEvent); ok {
			modeEvs = append(modeEvs, me)
		}
	})
	defer unsub()

	s.Reset()
	if st := s.PlanState(); st.Mode != ModeDefault || st.Draft != "" || st.DraftStale {
		t.Fatalf("after Reset: %+v", st)
	}
	if len(modeEvs) != 1 || modeEvs[0] != (CollaborationModeChangedEvent{Old: ModePlan, New: ModeDefault}) {
		t.Fatalf("modeEvs after Reset = %+v", modeEvs)
	}
}

func TestPlanConcurrencyBusyAndCloseSafety(t *testing.T) {
	s := newReminderTestSession(t, WithPlan())

	started := make(chan struct{})
	release := make(chan struct{})
	s.runCfg.Stream = func(ctx context.Context, model string, _ provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		select {
		case <-started:
		default:
			close(started)
		}
		select {
		case <-release:
			return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
				Content: agentcore.ContentList{agentcore.NewTextContent("done")},
			})
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	runDone := make(chan error, 1)
	go func() {
		_, err := s.RequestPlan(context.Background(), "concurrent")
		runDone <- err
	}()

	<-started

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 50 {
				_ = s.PlanState()
			}
		}()
	}

	if err := s.SetCollaborationMode(context.Background(), ModeDefault); !errors.Is(err, ErrSessionBusy) {
		t.Fatalf("SetCollaborationMode while running = %v, want ErrSessionBusy", err)
	}
	if st := s.PlanState(); !st.Running {
		t.Fatal("expected PlanState().Running == true during active Plan run")
	}

	close(release)
	if err := <-runDone; err != nil {
		t.Fatalf("RequestPlan: %v", err)
	}
	wg.Wait()

	if st := s.PlanState(); st.Running || st.Draft != "done" {
		t.Fatalf("after run settled: %+v", st)
	}

	// Closing during an active Plan run settles cleanly without race or deadlock.
	started2 := make(chan struct{})
	s.runCfg.Stream = func(ctx context.Context, _ string, _ provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		close(started2)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	runDone2 := make(chan error, 1)
	go func() {
		_, err := s.RequestPlan(context.Background(), "abort-by-close")
		runDone2 <- err
	}()
	<-started2
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	<-runDone2
	if st := s.PlanState(); st.Running {
		t.Fatal("PlanState().Running must be false after Close")
	}
}

func TestPlanCloseAlwaysDeliversAgentSettledAndSilencesAfter(t *testing.T) {
	for i := range 10 {
		s := newReminderTestSession(t, WithPlan())
		var (
			mu          sync.Mutex
			settledCnt  int
			afterClosed int
			closed      atomic.Bool
		)
		unsub := s.Subscribe(func(ev Event) {
			mu.Lock()
			defer mu.Unlock()
			if closed.Load() {
				afterClosed++
			}
			if _, ok := ev.(AgentSettledEvent); ok {
				settledCnt++
			}
		})
		started := make(chan struct{})
		s.runCfg.Stream = func(ctx context.Context, _ string, _ provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
			close(started)
			<-ctx.Done()
			return nil, ctx.Err()
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _ = s.RequestPlan(context.Background(), "cancel-by-close")
		}()
		<-started
		if err := s.Close(); err != nil {
			t.Fatalf("iter %d Close: %v", i, err)
		}
		closed.Store(true)
		<-done
		s.emitEvent(PlanDraftUpdatedEvent{Draft: "should-drop"})
		unsub()

		mu.Lock()
		gotSettled := settledCnt
		gotAfter := afterClosed
		mu.Unlock()
		if gotSettled != 1 {
			t.Fatalf("iter %d: expected exactly 1 AgentSettledEvent before Close returned, got %d", i, gotSettled)
		}
		if gotAfter != 0 {
			t.Fatalf("iter %d: received %d events after Close returned", i, gotAfter)
		}
	}
}

func TestPlanRequestPlanAtomicAgainstConcurrentModeSwitch(t *testing.T) {
	for range 10 {
		s := newReminderTestSession(t)
		var sawWritable atomic.Bool
		s.runCfg.Stream = func(ctx context.Context, model string, llmCtx provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
			for _, tl := range llmCtx.Tools {
				if tl.Name() == "bash" || tl.Name() == "write" || tl.Name() == "edit" {
					sawWritable.Store(true)
				}
			}
			return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
				Content: agentcore.ContentList{agentcore.NewTextContent("atomic plan")},
			})
		}

		stopFlip := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stopFlip:
					return
				default:
					_ = s.SetCollaborationMode(context.Background(), ModeDefault)
				}
			}
		}()

		_, err := s.RequestPlan(context.Background(), "must stay read-only")
		close(stopFlip)
		wg.Wait()
		if err != nil && !errors.Is(err, ErrSessionBusy) {
			t.Fatalf("RequestPlan unexpected err: %v", err)
		}
		if sawWritable.Load() {
			t.Fatal("RequestPlan ran with writable tools due to concurrent SetCollaborationMode race")
		}
	}
}

func TestPlanDraftUpdatedEventOnSwitchLeafAndReset(t *testing.T) {
	store := session.NewMemoryStore()
	s := newReminderTestSession(t, WithSessionStore(store), WithPlan())

	draftText := "plan A"
	s.runCfg.Stream = func(ctx context.Context, model string, _ provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
			Content: agentcore.ContentList{agentcore.NewTextContent(draftText)},
		})
	}

	if _, err := s.RequestPlan(context.Background(), "branch A"); err != nil {
		t.Fatal(err)
	}
	leafA := s.LeafID()

	draftText = "plan B"
	if _, err := s.RequestPlan(context.Background(), "branch B"); err != nil {
		t.Fatal(err)
	}
	leafB := s.LeafID()

	var (
		mu       sync.Mutex
		draftEvs []PlanDraftUpdatedEvent
		modeEvs  []CollaborationModeChangedEvent
	)
	unsub := s.Subscribe(func(ev Event) {
		mu.Lock()
		defer mu.Unlock()
		switch e := ev.(type) {
		case PlanDraftUpdatedEvent:
			draftEvs = append(draftEvs, e)
		case CollaborationModeChangedEvent:
			modeEvs = append(modeEvs, e)
		}
	})
	defer unsub()

	// Switch between two ModePlan branches with different drafts: mode unchanged, draft event emitted.
	if err := s.SwitchLeaf(context.Background(), leafA); err != nil {
		t.Fatalf("SwitchLeaf(leafA): %v", err)
	}
	if err := s.SwitchLeaf(context.Background(), leafB); err != nil {
		t.Fatalf("SwitchLeaf(leafB): %v", err)
	}

	// Switch to ModeDefault while retaining draft B, then Reset: mode unchanged, draft cleared event emitted.
	if err := s.SetCollaborationMode(context.Background(), ModeDefault); err != nil {
		t.Fatalf("SetCollaborationMode(default): %v", err)
	}
	s.Reset()

	mu.Lock()
	defer mu.Unlock()
	if len(draftEvs) != 3 {
		t.Fatalf("draftEvs = %+v, want 3 events (plan A, plan B, empty)", draftEvs)
	}
	if draftEvs[0] != (PlanDraftUpdatedEvent{Draft: "plan A", Stale: false}) ||
		draftEvs[1] != (PlanDraftUpdatedEvent{Draft: "plan B", Stale: false}) ||
		draftEvs[2] != (PlanDraftUpdatedEvent{Draft: "", Stale: false}) {
		t.Fatalf("unexpected draftEvs: %+v", draftEvs)
	}
	if len(modeEvs) != 1 || modeEvs[0] != (CollaborationModeChangedEvent{Old: ModePlan, New: ModeDefault}) {
		t.Fatalf("modeEvs = %+v, want single plan->default transition", modeEvs)
	}
}

func TestPlanModeAllowsGitInspectAndRespectsDisallowedPolicy(t *testing.T) {
	dir := t.TempDir()
	s := newReminderTestSession(t, WithWorkingDir(dir), WithPlan())

	var sawTools []string
	var sawGitInspectResult string
	step := 0
	s.runCfg.Stream = func(ctx context.Context, model string, llmCtx provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		step++
		if step == 1 {
			for _, tl := range llmCtx.Tools {
				sawTools = append(sawTools, tl.Name())
			}
			return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
				Content: agentcore.ContentList{
					agentcore.ToolCallContent{ID: "gi-1", Name: "git_inspect", Arguments: mustRawJSON(t, map[string]any{"op": "status"})},
				},
				StopReason: agentcore.StopReasonToolUse,
			})
		}
		for _, m := range llmCtx.Messages {
			if tr, ok := m.(agentcore.ToolResultMessage); ok && tr.ToolCallID == "gi-1" {
				sawGitInspectResult = planTestMsgText(tr)
			}
		}
		return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
			Content: agentcore.ContentList{agentcore.NewTextContent("done")},
		})
	}
	if _, err := s.RequestPlan(context.Background(), "check git status"); err != nil {
		t.Fatalf("RequestPlan: %v", err)
	}
	if !slices.Contains(sawTools, "git_inspect") {
		t.Fatalf("Plan mode must expose git_inspect, got %v", sawTools)
	}
	if slices.Contains(sawTools, "bash") {
		t.Fatalf("Plan mode must still exclude bare bash, got %v", sawTools)
	}
	if !strings.Contains(strings.ToLower(sawGitInspectResult), "not a git repository") {
		t.Fatalf("unexpected git_inspect result on non-git dir: %q", sawGitInspectResult)
	}

	// WithDisallowedTools("git_inspect") must remove it in both default and Plan mode.
	restricted := newReminderTestSession(t, WithWorkingDir(dir), WithDisallowedTools("git_inspect"), WithPlan())
	if slices.Contains(restricted.ToolNames(), "git_inspect") {
		t.Fatalf("disallowed git_inspect leaked into default tools: %v", restricted.ToolNames())
	}
	var restrictedPlanTools []string
	restricted.runCfg.Stream = func(ctx context.Context, model string, llmCtx provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		for _, tl := range llmCtx.Tools {
			restrictedPlanTools = append(restrictedPlanTools, tl.Name())
		}
		return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
			Content: agentcore.ContentList{agentcore.NewTextContent("ok")},
		})
	}
	if _, err := restricted.RequestPlan(context.Background(), "plan without git_inspect"); err != nil {
		t.Fatalf("RequestPlan(restricted): %v", err)
	}
	if slices.Contains(restrictedPlanTools, "git_inspect") {
		t.Fatalf("disallowed git_inspect leaked into Plan mode tools: %v", restrictedPlanTools)
	}
}
