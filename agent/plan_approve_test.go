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
	"testing"

	"github.com/sparrow-agent/sparrow-agent/config"
	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	internalplan "github.com/sparrow-agent/sparrow-agent/internal/plan"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
	"github.com/sparrow-agent/sparrow-agent/session"
)

func TestPlanSubmitPlanMixedBatchAndNoChatOverwrite(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("alpha"), 0o644); err != nil {
		t.Fatal(err)
	}
	store := session.NewMemoryStore()
	s := newReminderTestSession(t, WithWorkingDir(dir), WithSessionStore(store), WithPlan())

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

	step := 0
	s.runCfg.Stream = func(ctx context.Context, model string, llmCtx provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		step++
		switch step {
		case 1:
			// Mixed batch: read + submit_plan in one turn must still stop the run after turn end.
			return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
				Content: agentcore.ContentList{
					agentcore.ToolCallContent{ID: "tc-read", Name: "read", Arguments: mustRawJSON(t, map[string]any{"path": "a.txt"})},
					agentcore.ToolCallContent{ID: "tc-submit", Name: internalplan.SubmitPlanToolName, Arguments: mustRawJSON(t, map[string]any{"plan": "## Structured\n1. Step A", "summary": "A"})},
				},
				StopReason: agentcore.StopReasonToolUse,
			})
		case 2:
			// Clarifying Q&A reply in plain text must NOT overwrite or stale the structured draft.
			return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
				Content: agentcore.ContentList{agentcore.NewTextContent("Option A is faster than Option B.")},
			})
		default:
			return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
				Content: agentcore.ContentList{agentcore.NewTextContent("unexpected extra turn")},
			})
		}
	}

	if _, err := s.RequestPlan(context.Background(), "design feature"); err != nil {
		t.Fatalf("RequestPlan: %v", err)
	}
	if step != 1 {
		t.Fatalf("mixed read + submit_plan turn must stop immediately, got %d turns", step)
	}
	if st := s.PlanState(); st.Draft != "## Structured\n1. Step A" || st.DraftStale {
		t.Fatalf("PlanState after submit_plan = %+v", st)
	}

	// Follow-up clarifying question answered in plain text.
	if _, err := s.Prompt(context.Background(), "A or B?"); err != nil {
		t.Fatalf("clarifying Prompt: %v", err)
	}
	if step != 2 {
		t.Fatalf("expected 2 total model calls, got %d", step)
	}
	if st := s.PlanState(); st.Draft != "## Structured\n1. Step A" || st.DraftStale {
		t.Fatalf("clarifying reply must not overwrite or stale structured draft, got %+v", st)
	}

	// ModeDefault must never expose submit_plan.
	if err := s.SetCollaborationMode(context.Background(), ModeDefault); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(s.ToolNames(), internalplan.SubmitPlanToolName) {
		t.Fatalf("submit_plan must not leak into ModeDefault tools: %v", s.ToolNames())
	}

	mu.Lock()
	defer mu.Unlock()
	if len(draftEvs) != 1 || draftEvs[0].ToolCallID != "tc-submit" || draftEvs[0].Stale || draftEvs[0].Draft != "## Structured\n1. Step A" {
		t.Fatalf("unexpected draftEvs: %+v", draftEvs)
	}
}

func TestApprovePlanErrorsAndKeepContext(t *testing.T) {
	store := session.NewMemoryStore()
	s := newReminderTestSession(t, WithSessionStore(store), WithPlan())

	// No draft -> ErrNoPlanDraft, stays in ModePlan.
	if _, err := s.ApprovePlan(context.Background(), ApprovePlanOptions{Target: ApprovalKeepContext}); !errors.Is(err, ErrNoPlanDraft) {
		t.Fatalf("ApprovePlan(empty) = %v, want ErrNoPlanDraft", err)
	}
	if s.PlanState().Mode != ModePlan {
		t.Fatal("session must remain in ModePlan after ErrNoPlanDraft")
	}

	// Draft v1, then failed revision -> stale.
	fail := false
	s.runCfg.Stream = func(ctx context.Context, model string, _ provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		if fail {
			return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
				StopReason:   agentcore.StopReasonError,
				ErrorMessage: "provider down",
			})
		}
		return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
			Content: agentcore.ContentList{agentcore.NewTextContent("Draft Keep")},
		})
	}
	if _, err := s.RequestPlan(context.Background(), "v1"); err != nil {
		t.Fatal(err)
	}
	fail = true
	if _, err := s.RequestPlan(context.Background(), "v2-fail"); err == nil {
		t.Fatal("expected failed revision error")
	}
	if !s.PlanState().DraftStale {
		t.Fatal("expected DraftStale == true")
	}

	// Stale draft without confirmation -> ErrStaleDraft, idempotent.
	if _, err := s.ApprovePlan(context.Background(), ApprovePlanOptions{Target: ApprovalKeepContext}); !errors.Is(err, ErrStaleDraft) {
		t.Fatalf("ApprovePlan(stale) = %v, want ErrStaleDraft", err)
	}
	if st := s.PlanState(); st.Mode != ModePlan || !st.DraftStale {
		t.Fatalf("ErrStaleDraft must leave mode & stale untouched: %+v", st)
	}

	// AllowStaleDraft: true -> exits Plan and persists approved plan UserMessage.
	handoff, err := s.ApprovePlan(context.Background(), ApprovePlanOptions{
		Target:          ApprovalKeepContext,
		AllowStaleDraft: true,
	})
	if err != nil {
		t.Fatalf("ApprovePlan(allow stale): %v", err)
	}
	if handoff.Session != s || handoff.Target != ApprovalKeepContext {
		t.Fatalf("unexpected handoff: %+v", handoff)
	}
	if st := s.PlanState(); st.Mode != ModeDefault || st.DraftStale {
		t.Fatalf("expected ModeDefault and cleared stale after approval: %+v", st)
	}

	msgCountBefore := len(s.agentCtx.Messages)
	s.runCfg.Stream = func(ctx context.Context, model string, llmCtx provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		nonReminder := 0
		for _, m := range llmCtx.Messages {
			if !strings.HasPrefix(planTestMsgText(m), "<system-reminder>") {
				nonReminder++
			}
		}
		if nonReminder != msgCountBefore {
			t.Errorf("handoff.Run must not duplicate user message: got %d non-reminder messages, want %d", nonReminder, msgCountBefore)
		}
		return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
			Content: agentcore.ContentList{agentcore.NewTextContent("implemented")},
		})
	}
	reply, err := handoff.Run(context.Background(), nil)
	if err != nil || reply != "implemented" {
		t.Fatalf("handoff.Run = (%q, %v)", reply, err)
	}

	// Resume must still contain the approved plan message in persisted history.
	resumed, err := Resume(context.Background(), store, s.ID(),
		WithBaseURL("http://127.0.0.1:1/v1"),
		WithProtocol("openai"),
		WithAPIKey("test-key"),
	)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	defer func() { _ = resumed.Close() }()
	foundPlan := false
	for _, m := range resumed.agentCtx.Messages {
		if strings.Contains(planTestMsgText(m), "<approved_plan>\nDraft Keep\n</approved_plan>") {
			foundPlan = true
			break
		}
	}
	if !foundPlan {
		t.Fatal("approved plan UserMessage missing after Resume")
	}
}

func TestApprovePlanFreshSessionAndFactory(t *testing.T) {
	store := session.NewMemoryStore()
	planner := newReminderTestSession(t, WithSessionStore(store), WithPlan())

	planner.runCfg.Stream = func(ctx context.Context, model string, _ provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
			Content: agentcore.ContentList{
				agentcore.ToolCallContent{ID: "sp-1", Name: internalplan.SubmitPlanToolName, Arguments: mustRawJSON(t, map[string]any{"plan": "## Fresh Plan\n- Ship it"})},
			},
			StopReason: agentcore.StopReasonToolUse,
		})
	}
	if _, err := planner.RequestPlan(context.Background(), "planning scratch chatter"); err != nil {
		t.Fatal(err)
	}
	plannerID := planner.ID()
	plannerMsgCount := len(planner.agentCtx.Messages)

	handoff, err := planner.ApprovePlan(context.Background(), ApprovePlanOptions{
		Target:      ApprovalFreshSession,
		ExecProfile: &ModelProfile{ThinkingLevel: "high"},
	})
	if err != nil {
		t.Fatalf("ApprovePlan(FreshSession): %v", err)
	}
	fresh := handoff.Session
	defer func() { _ = fresh.Close() }()

	if fresh.ID() == "" || fresh.ID() == plannerID {
		t.Fatalf("fresh session id = %q, must differ from planner %q", fresh.ID(), plannerID)
	}
	if handoff.OldSessionID != plannerID || fresh.PlanState().Mode != ModeDefault {
		t.Fatalf("unexpected handoff/mode: old=%q mode=%q", handoff.OldSessionID, fresh.PlanState().Mode)
	}
	if fresh.ThinkingLevel() != "high" {
		t.Fatalf("ExecProfile thinking_level not applied: got %q", fresh.ThinkingLevel())
	}

	tr, err := store.Get(fresh.ID())
	if err != nil {
		t.Fatalf("store.Get(fresh): %v", err)
	}
	if tr.Header.ParentSession != plannerID {
		t.Fatalf("fresh Header.ParentSession = %q, want %q", tr.Header.ParentSession, plannerID)
	}
	if len(fresh.agentCtx.Messages) != 1 {
		t.Fatalf("fresh session must contain only approved plan message, got %d", len(fresh.agentCtx.Messages))
	}
	firstText := planTestMsgText(fresh.agentCtx.Messages[0])
	if !strings.Contains(firstText, "Fresh Plan") || !strings.Contains(firstText, plannerID) {
		t.Fatalf("unexpected fresh plan message: %q", firstText)
	}
	if strings.Contains(firstText, "planning scratch chatter") {
		t.Fatal("fresh session must not leak planning scratch conversation")
	}

	// Planning session remains intact and exited Plan mode.
	if planner.PlanState().Mode != ModeDefault {
		t.Fatalf("planner must exit Plan mode, got %q", planner.PlanState().Mode)
	}
	if len(planner.agentCtx.Messages) != plannerMsgCount {
		t.Fatalf("planner history altered: got %d want %d", len(planner.agentCtx.Messages), plannerMsgCount)
	}

	// Verify custom WithPlanSessionFactory hook.
	factoryCalled := false
	customPlanner := newReminderTestSession(t,
		WithSessionStore(store),
		WithPlan(),
		WithPlanSessionFactory(func(_ context.Context, _ *Session) (*Session, error) {
			factoryCalled = true
			return newReminderTestSession(t, WithSessionStore(store)), nil
		}),
	)
	customPlanner.runCfg.Stream = planner.runCfg.Stream
	if _, err := customPlanner.RequestPlan(context.Background(), "factory test"); err != nil {
		t.Fatal(err)
	}
	fh, err := customPlanner.ApprovePlan(context.Background(), ApprovePlanOptions{Target: ApprovalFreshSession})
	if err != nil {
		t.Fatalf("ApprovePlan(factory): %v", err)
	}
	if !factoryCalled || fh.Session.ID() == customPlanner.ID() {
		t.Fatalf("factory hook failed: called=%v freshID=%q", factoryCalled, fh.Session.ID())
	}
}

func TestApprovePlanGoalLifecycleAndEvidence(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "proof.txt"), []byte("TESTS_PASSED_OK"), 0o644); err != nil {
		t.Fatal(err)
	}
	store := session.NewMemoryStore()
	s := newReminderTestSession(t, WithWorkingDir(dir), WithSessionStore(store), WithPlan())

	var (
		mu      sync.Mutex
		goalEvs []GoalStateChangedEvent
	)
	unsub := s.Subscribe(func(ev Event) {
		if ge, ok := ev.(GoalStateChangedEvent); ok {
			mu.Lock()
			goalEvs = append(goalEvs, ge)
			mu.Unlock()
		}
	})
	defer unsub()

	s.runCfg.Stream = func(ctx context.Context, model string, _ provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
			Content: agentcore.ContentList{agentcore.NewTextContent("Verify proof.txt")},
		})
	}
	if _, err := s.RequestPlan(context.Background(), "verify"); err != nil {
		t.Fatal(err)
	}

	handoff, err := s.ApprovePlan(context.Background(), ApprovePlanOptions{
		Target:          ApprovalGoal,
		GoalTokenBudget: 500,
	})
	if err != nil {
		t.Fatalf("ApprovePlan(Goal): %v", err)
	}
	if handoff.Session.GoalState().Status != GoalActive {
		t.Fatalf("expected active goal, got %+v", handoff.Session.GoalState())
	}

	turn := 0
	s.runCfg.Stream = func(ctx context.Context, model string, llmCtx provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		turn++
		switch turn {
		case 1:
			// Forged evidence must be rejected by goal_complete.
			return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
				Content: agentcore.ContentList{
					agentcore.ToolCallContent{ID: "gc-bad", Name: "goal_complete", Arguments: mustRawJSON(t, map[string]any{"summary": "all done", "evidence": "FAKE_EVIDENCE"})},
				},
				StopReason: agentcore.StopReasonToolUse,
			})
		case 2:
			// Perform a real read verification.
			return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
				Content: agentcore.ContentList{
					agentcore.ToolCallContent{ID: "rd-1", Name: "read", Arguments: mustRawJSON(t, map[string]any{"path": "proof.txt"})},
				},
				StopReason: agentcore.StopReasonToolUse,
			})
		default:
			// Quote verified output -> succeeds and terminates.
			return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
				Content: agentcore.ContentList{
					agentcore.ToolCallContent{ID: "gc-ok", Name: "goal_complete", Arguments: mustRawJSON(t, map[string]any{"summary": "verified ok", "evidence": "TESTS_PASSED_OK"})},
				},
				StopReason: agentcore.StopReasonToolUse,
			})
		}
	}

	if _, err := handoff.Run(context.Background(), nil); err != nil {
		t.Fatalf("goal handoff.Run: %v", err)
	}
	if st := s.GoalState(); st.Status != GoalComplete || st.Summary != "verified ok" {
		t.Fatalf("expected GoalComplete, got %+v", st)
	}

	// Token budget exhaustion path.
	if err := s.StartGoal(context.Background(), "budget test", 10); err != nil {
		t.Fatal(err)
	}
	s.runCfg.Stream = func(ctx context.Context, model string, _ provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
			Content: agentcore.ContentList{agentcore.NewTextContent("working")},
			Usage:   &agentcore.Usage{OutputTokens: 25},
		})
	}
	if _, err := s.Prompt(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	if st := s.GoalState(); st.Status != GoalBudgetLimited {
		t.Fatalf("expected GoalBudgetLimited, got %+v", st)
	}

	// Blocked path.
	if err := s.StartGoal(context.Background(), "blocked test", 0); err != nil {
		t.Fatal(err)
	}
	s.runCfg.Stream = func(ctx context.Context, model string, _ provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
			Content: agentcore.ContentList{
				agentcore.ToolCallContent{ID: "gb-1", Name: "goal_blocked", Arguments: json.RawMessage(`{"reason":"missing key","evidence":"ENV unset"}`)},
			},
			StopReason: agentcore.StopReasonToolUse,
		})
	}
	if _, err := s.Prompt(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	if st := s.GoalState(); st.Status != GoalBlocked || st.BlockReason != "missing key" {
		t.Fatalf("expected GoalBlocked, got %+v", st)
	}

	mu.Lock()
	gotGoalEvs := len(goalEvs)
	mu.Unlock()
	if gotGoalEvs < 4 {
		t.Fatalf("expected GoalStateChangedEvents for start/complete/budget/blocked, got %d", gotGoalEvs)
	}
}

func TestGoalFollowUpAndSteerStayOpenAcrossContinuations(t *testing.T) {
	s := newReminderTestSession(t)
	if err := s.StartGoal(context.Background(), "queue stays open", 0); err != nil {
		t.Fatal(err)
	}

	var (
		turn        int
		sawSteer    bool
		sawFollowUp bool
		steerErr    error
		followErr   error
	)
	s.runCfg.Stream = func(ctx context.Context, model string, llmCtx provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		turn++
		for _, m := range llmCtx.Messages {
			txt := planTestMsgText(m)
			if strings.Contains(txt, "goal-steer-note") {
				sawSteer = true
			}
			if strings.Contains(txt, "goal-followup-note") {
				sawFollowUp = true
			}
		}
		if turn == 2 {
			// After synthetic GoalContinuationPrompt ran on turn 2, queueOpen must still be true.
			steerErr = s.Steer(context.Background(), "goal-steer-note")
			followErr = s.FollowUp(context.Background(), "goal-followup-note")
			return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
				Content: agentcore.ContentList{agentcore.NewTextContent("turn 2 continuing")},
			})
		}
		if turn >= 4 {
			return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
				Content: agentcore.ContentList{
					agentcore.ToolCallContent{ID: "gb-q", Name: "goal_blocked", Arguments: json.RawMessage(`{"reason":"done","evidence":"checked"}`)},
				},
				StopReason: agentcore.StopReasonToolUse,
			})
		}
		return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
			Content: agentcore.ContentList{agentcore.NewTextContent("working")},
		})
	}

	if _, err := s.Prompt(context.Background(), "start"); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	if steerErr != nil || followErr != nil {
		t.Fatalf("Steer/FollowUp must succeed during active goal continuation: steer=%v follow=%v", steerErr, followErr)
	}
	if !sawSteer && !sawFollowUp {
		t.Fatalf("expected queued messages to remain open and delivered: steer=%v follow=%v", sawSteer, sawFollowUp)
	}
}

func TestApprovePlanExecProfileAtomicAndPreservesTailReuse(t *testing.T) {
	store := session.NewMemoryStore()
	s := newReminderTestSession(t, WithSessionStore(store), WithPlan())

	s.runCfg.Stream = func(ctx context.Context, model string, _ provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
			Content: agentcore.ContentList{agentcore.NewTextContent("Atomic Exec Plan")},
		})
	}
	if _, err := s.RequestPlan(context.Background(), "draft"); err != nil {
		t.Fatal(err)
	}
	msgsBefore := len(s.agentCtx.Messages)

	// Invalid ExecProfile must fail without exiting Plan mode or appending approved-plan message.
	if _, err := s.ApprovePlan(context.Background(), ApprovePlanOptions{
		Target:      ApprovalKeepContext,
		ExecProfile: &ModelProfile{ThinkingLevel: "bogus"},
	}); err == nil {
		t.Fatal("expected error for invalid ExecProfile thinking level")
	}
	if s.PlanState().Mode != ModePlan {
		t.Fatal("session must remain in ModePlan after invalid ExecProfile")
	}
	if len(s.agentCtx.Messages) != msgsBefore {
		t.Fatalf("failed ApprovePlan must not append message: got %d want %d", len(s.agentCtx.Messages), msgsBefore)
	}

	// Valid ExecProfile applies before exiting Plan and persisting approved-plan message,
	// so handoff.Run reuses the approved-plan tail without duplicating a user turn.
	handoff, err := s.ApprovePlan(context.Background(), ApprovePlanOptions{
		Target:      ApprovalKeepContext,
		ExecProfile: &ModelProfile{ThinkingLevel: "high"},
	})
	if err != nil {
		t.Fatalf("ApprovePlan(valid ExecProfile): %v", err)
	}
	if s.ThinkingLevel() != "high" {
		t.Fatalf("ThinkingLevel = %q, want high", s.ThinkingLevel())
	}
	expectedMsgs := len(s.agentCtx.Messages)
	s.runCfg.Stream = func(ctx context.Context, model string, llmCtx provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		nonReminder := 0
		for _, m := range llmCtx.Messages {
			if !strings.HasPrefix(planTestMsgText(m), "<system-reminder>") {
				nonReminder++
			}
		}
		if nonReminder != expectedMsgs {
			t.Errorf("handoff.Run duplicated user message after ExecProfile change: got %d want %d", nonReminder, expectedMsgs)
		}
		return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
			Content: agentcore.ContentList{agentcore.NewTextContent("done")},
		})
	}
	if _, err := handoff.Run(context.Background(), nil); err != nil {
		t.Fatalf("handoff.Run: %v", err)
	}
}

func TestFreshSessionInheritsNarrowedToolSetAndIsolatesExecCredentials(t *testing.T) {
	store := session.NewMemoryStore()

	// 1. Runtime SetTools("-bash", "-write") must carry over to fresh session.
	s := newReminderTestSession(t, WithSessionStore(store), WithPlan())
	if err := s.SetTools("-bash", "-write"); err != nil {
		t.Fatalf("SetTools: %v", err)
	}
	s.runCfg.Stream = func(ctx context.Context, model string, _ provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
			Content: agentcore.ContentList{agentcore.NewTextContent("narrow plan")},
		})
	}
	if _, err := s.RequestPlan(context.Background(), "draft"); err != nil {
		t.Fatal(err)
	}
	parentID := s.ID()
	handoff, err := s.ApprovePlan(context.Background(), ApprovePlanOptions{Target: ApprovalFreshSession})
	if err != nil {
		t.Fatalf("ApprovePlan(FreshSession): %v", err)
	}
	fresh := handoff.Session
	defer func() { _ = fresh.Close() }()
	for _, banned := range []string{"bash", "write"} {
		if slices.Contains(fresh.ToolNames(), banned) {
			t.Fatalf("fresh session re-enabled disabled tool %q: %v", banned, fresh.ToolNames())
		}
	}

	// 2. Resumed session with persisted narrow tool set must not fail-open on fresh approval.
	resumed, err := Resume(context.Background(), store, parentID,
		WithBaseURL("http://127.0.0.1:1/v1"),
		WithProtocol("openai"),
		WithAPIKey("parent-secret"),
		WithModelConfig(config.ModelEntry{ID: "test-model", ContextWindow: config.IntVal(64000)}),
		WithConfig(config.Config{
			Provider: "openai",
			BaseURL:  "http://127.0.0.1:1/v1",
			Protocol: "openai",
			APIKey:   "parent-app-secret",
		}, nil),
	)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	defer func() { _ = resumed.Close() }()
	resumed.runCfg.Stream = s.runCfg.Stream
	if _, err := resumed.RequestPlan(context.Background(), "resumed draft"); err != nil {
		t.Fatal(err)
	}
	rh, err := resumed.ApprovePlan(context.Background(), ApprovePlanOptions{Target: ApprovalFreshSession})
	if err != nil {
		t.Fatalf("resumed ApprovePlan(FreshSession): %v", err)
	}
	defer func() { _ = rh.Session.Close() }()
	for _, banned := range []string{"bash", "write"} {
		if slices.Contains(rh.Session.ToolNames(), banned) {
			t.Fatalf("fresh session from resumed parent re-enabled %q: %v", banned, rh.Session.ToolNames())
		}
	}

	// 3. ExecProfile.Model switching to a different model clears parent API key,
	// custom baseURL/provider/protocol, explicit modelEntry, and appCfg overrides.
	childCfg, _ := resumed.freshSessionConfigLocked(&ModelProfile{Model: "claude-opus-4-8", ThinkingLevel: "high"})
	if childCfg.apiKey != "" || childCfg.baseURL != "" || childCfg.provider != "" || childCfg.protocol != "" || childCfg.modelEntry != nil {
		t.Fatalf("ExecProfile.Model leaked parent credentials/routing: apiKey=%q baseURL=%q provider=%q protocol=%q modelEntry=%v",
			childCfg.apiKey, childCfg.baseURL, childCfg.provider, childCfg.protocol, childCfg.modelEntry)
	}
	if childCfg.appCfg != nil && (childCfg.appCfg.APIKey != "" || childCfg.appCfg.BaseURL != "" || childCfg.appCfg.Provider != "" || childCfg.appCfg.Protocol != "") {
		t.Fatalf("ExecProfile.Model leaked parent appCfg credentials/routing: %+v", childCfg.appCfg)
	}
	if childCfg.model != "claude-opus-4-8" || childCfg.thinking != "high" {
		t.Fatalf("unexpected child model/thinking: %q / %q", childCfg.model, childCfg.thinking)
	}

	// 4. Default fresh path after switching provider clears stale constructor provider & apiKey.
	t.Setenv("ANTHROPIC_API_KEY", "test-anthropic-key")
	switched := newReminderTestSession(t,
		WithSessionStore(store),
		WithProvider("openai"),
		WithAPIKey("openai-only-secret"),
		WithConfig(config.Config{
			Provider: "openai",
			BaseURL:  "http://127.0.0.1:1/v1",
			Protocol: "openai",
			APIKey:   "openai-app-secret",
		}, nil),
	)
	if err := switched.SetModel("claude-opus-4-8", WithModelProvider("anthropic"), WithModelBaseURL("http://127.0.0.1:2", "anthropic")); err != nil {
		t.Fatalf("SetModel(anthropic): %v", err)
	}
	switched.providerExplicit = false
	swCfg, _ := switched.freshSessionConfigLocked(nil)
	if swCfg.provider != "" || swCfg.providerSet {
		t.Fatalf("stale constructor provider leaked: provider=%q set=%v", swCfg.provider, swCfg.providerSet)
	}
	if swCfg.apiKey != "" {
		t.Fatalf("parent openai apiKey leaked after switching to anthropic: %q", swCfg.apiKey)
	}
	if swCfg.appCfg != nil && (swCfg.appCfg.APIKey != "" || swCfg.appCfg.Provider != "" || swCfg.appCfg.BaseURL != "" || swCfg.appCfg.Protocol != "") {
		t.Fatalf("stale appCfg routing/credentials leaked: %+v", swCfg.appCfg)
	}

	// 5. SetModel with explicit WithModelAPIKey on a non-base provider is inherited
	// strictly for that active provider.
	if err := switched.SetModel("claude-opus-4-8", WithModelProvider("anthropic"), WithModelBaseURL("http://127.0.0.1:2", "anthropic"), WithModelAPIKey("anthropic-explicit-secret")); err != nil {
		t.Fatalf("SetModel(anthropic explicit key): %v", err)
	}
	swExplicitCfg, _ := switched.freshSessionConfigLocked(nil)
	if swExplicitCfg.apiKey != "anthropic-explicit-secret" {
		t.Fatalf("expected explicit anthropic key to be inherited, got %q", swExplicitCfg.apiKey)
	}
	// Switching ExecProfile.Model away clears that override again.
	swOtherCfg, _ := switched.freshSessionConfigLocked(&ModelProfile{Model: "gpt-4o"})
	if swOtherCfg.apiKey != "" {
		t.Fatalf("explicit anthropic key leaked to ExecProfile.Model=gpt-4o: %q", swOtherCfg.apiKey)
	}
}

type testExt struct {
	name      string
	registers int
	tool      Tool
}

func (e *testExt) Name() string { return e.name }
func (e *testExt) Register(r *ExtensionRegistry) error {
	e.registers++
	r.AddTools(e.tool)
	return nil
}

func TestFreshSessionFiltersDisabledExtensionToolWithoutExtraRegister(t *testing.T) {
	store := session.NewMemoryStore()
	ext := &testExt{
		name: "ext-test",
		tool: Tool{
			Name:        "ext_mutator",
			Description: "extension tool",
			Schema:      json.RawMessage(`{"type":"object"}`),
			Execute: func(context.Context, ToolCall, func(ToolResult)) (ToolResult, error) {
				return ToolResult{}, nil
			},
		},
	}
	s := newReminderTestSession(t, WithSessionStore(store), WithExtensions(ext), WithPlan())
	if ext.registers != 1 {
		t.Fatalf("expected 1 initial Register, got %d", ext.registers)
	}
	if err := s.SetTools("-ext_mutator"); err != nil {
		t.Fatalf("SetTools(-ext_mutator): %v", err)
	}
	s.runCfg.Stream = func(ctx context.Context, model string, _ provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
			Content: agentcore.ContentList{agentcore.NewTextContent("ext plan")},
		})
	}
	if _, err := s.RequestPlan(context.Background(), "plan"); err != nil {
		t.Fatal(err)
	}
	handoff, err := s.ApprovePlan(context.Background(), ApprovePlanOptions{Target: ApprovalFreshSession})
	if err != nil {
		t.Fatalf("ApprovePlan(FreshSession): %v", err)
	}
	defer func() { _ = handoff.Session.Close() }()

	// Exactly 2 Register calls total: parent init + child init (none during config snapshot).
	if ext.registers != 2 {
		t.Fatalf("ext.Register called %d times, want 2 (no extra call during approval)", ext.registers)
	}
	if slices.Contains(handoff.Session.ToolNames(), "ext_mutator") {
		t.Fatalf("fresh session re-enabled disabled extension tool: %v", handoff.Session.ToolNames())
	}
	tr, err := store.Get(handoff.Session.ID())
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(tr.Header.ActiveTools, "ext_mutator") {
		t.Fatalf("fresh session header ActiveTools still contains ext_mutator: %v", tr.Header.ActiveTools)
	}
}
