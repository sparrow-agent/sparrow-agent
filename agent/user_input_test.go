package agent

import (
	"context"
	"encoding/json"
	"errors"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
	"github.com/sparrow-agent/sparrow-agent/session"
)

func askUserArgsJSON(t *testing.T, id, question string) json.RawMessage {
	t.Helper()
	return mustRawJSON(t, map[string]any{
		"questions": []any{
			map[string]any{
				"id":          id,
				"question":    question,
				"options":     []any{map[string]any{"label": "JWT"}, map[string]any{"label": "Session"}},
				"allow_other": true,
			},
		},
	})
}

func TestUserInputEventDrivenAndResolved(t *testing.T) {
	s := newReminderTestSession(t, WithPlan())
	var (
		sawReq      UserInputRequestEvent
		sawResolved UserInputResolvedEvent
		toolResult  string
	)
	unsub := s.Subscribe(func(ev Event) {
		switch e := ev.(type) {
		case UserInputRequestEvent:
			sawReq = e
			go func(id string) {
				if err := s.RespondUserInput(id, []UserInputAnswer{{ID: "auth", Selected: "JWT"}}); err != nil {
					t.Errorf("RespondUserInput: %v", err)
				}
			}(e.RequestID)
		case UserInputResolvedEvent:
			sawResolved = e
		}
	})
	defer unsub()

	step := 0
	s.runCfg.Stream = func(ctx context.Context, model string, llmCtx provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		step++
		if step == 1 {
			return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
				Content: agentcore.ContentList{
					agentcore.ToolCallContent{ID: "au-1", Name: "ask_user", Arguments: askUserArgsJSON(t, "auth", "Which auth?")},
				},
				StopReason: agentcore.StopReasonToolUse,
			})
		}
		for _, m := range llmCtx.Messages {
			if tr, ok := m.(agentcore.ToolResultMessage); ok && tr.ToolCallID == "au-1" {
				toolResult = planTestMsgText(tr)
			}
		}
		return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
			Content: agentcore.ContentList{agentcore.NewTextContent("planned with JWT")},
		})
	}

	reply, err := s.RequestPlan(context.Background(), "design auth")
	if err != nil {
		t.Fatalf("RequestPlan: %v", err)
	}
	if !strings.Contains(reply, "JWT") {
		t.Fatalf("unexpected reply: %q", reply)
	}
	if sawReq.RequestID == "" || sawReq.ToolCallID != "au-1" || len(sawReq.Questions) != 1 {
		t.Fatalf("unexpected UserInputRequestEvent: %+v", sawReq)
	}
	if sawResolved.RequestID != sawReq.RequestID || sawResolved.Cancelled {
		t.Fatalf("unexpected UserInputResolvedEvent: %+v", sawResolved)
	}
	if !strings.Contains(toolResult, `"status":"answered"`) || !strings.Contains(toolResult, `"selected":"JWT"`) {
		t.Fatalf("unexpected tool result JSON: %s", toolResult)
	}
}

func TestUserInputSyncRespondInsideSubscribeNoDeadlock(t *testing.T) {
	s := newReminderTestSession(t)
	var toolResult string
	unsub := s.Subscribe(func(ev Event) {
		if req, ok := ev.(UserInputRequestEvent); ok {
			if err := s.RespondUserInput(req.RequestID, []UserInputAnswer{{ID: "auth", OtherText: "mTLS"}}); err != nil {
				t.Errorf("sync RespondUserInput failed: %v", err)
			}
		}
	})
	defer unsub()

	step := 0
	s.runCfg.Stream = func(ctx context.Context, model string, llmCtx provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		step++
		if step == 1 {
			return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
				Content: agentcore.ContentList{
					agentcore.ToolCallContent{ID: "au-sync", Name: "ask_user", Arguments: askUserArgsJSON(t, "auth", "Which auth?")},
				},
				StopReason: agentcore.StopReasonToolUse,
			})
		}
		for _, m := range llmCtx.Messages {
			if tr, ok := m.(agentcore.ToolResultMessage); ok && tr.ToolCallID == "au-sync" {
				toolResult = planTestMsgText(tr)
			}
		}
		return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
			Content: agentcore.ContentList{agentcore.NewTextContent("ok")},
		})
	}
	if _, err := s.Prompt(context.Background(), "ask"); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	if !strings.Contains(toolResult, `"other_text":"mTLS"`) {
		t.Fatalf("unexpected tool result: %s", toolResult)
	}
}

func TestUserInputHandlerBypassesEventEmission(t *testing.T) {
	var handlerCalled bool
	s := newReminderTestSession(t, WithUserInputHandler(func(_ context.Context, req UserInputRequest) (UserInputResponse, error) {
		handlerCalled = true
		return UserInputResponse{Answers: []UserInputAnswer{{ID: req.Questions[0].ID, Selected: "Session"}}}, nil
	}))

	var sawRequestEvent bool
	unsub := s.Subscribe(func(ev Event) {
		if _, ok := ev.(UserInputRequestEvent); ok {
			sawRequestEvent = true
		}
	})
	defer unsub()

	var toolResult string
	step := 0
	s.runCfg.Stream = func(ctx context.Context, model string, llmCtx provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		step++
		if step == 1 {
			return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
				Content: agentcore.ContentList{
					agentcore.ToolCallContent{ID: "au-h", Name: "ask_user", Arguments: askUserArgsJSON(t, "auth", "Which auth?")},
				},
				StopReason: agentcore.StopReasonToolUse,
			})
		}
		for _, m := range llmCtx.Messages {
			if tr, ok := m.(agentcore.ToolResultMessage); ok && tr.ToolCallID == "au-h" {
				toolResult = planTestMsgText(tr)
			}
		}
		return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
			Content: agentcore.ContentList{agentcore.NewTextContent("done")},
		})
	}
	if _, err := s.Prompt(context.Background(), "ask via handler"); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	if !handlerCalled {
		t.Fatal("expected WithUserInputHandler callback to run")
	}
	if sawRequestEvent {
		t.Fatal("WithUserInputHandler mode must NOT emit UserInputRequestEvent")
	}
	if !strings.Contains(toolResult, `"selected":"Session"`) {
		t.Fatalf("unexpected tool result: %s", toolResult)
	}
}

func TestUserInputUnattendedFastFails(t *testing.T) {
	s := newReminderTestSession(t)
	var toolResult string
	step := 0
	s.runCfg.Stream = func(ctx context.Context, model string, llmCtx provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		step++
		if step == 1 {
			return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
				Content: agentcore.ContentList{
					agentcore.ToolCallContent{ID: "au-u", Name: "ask_user", Arguments: askUserArgsJSON(t, "auth", "Which auth?")},
				},
				StopReason: agentcore.StopReasonToolUse,
			})
		}
		for _, m := range llmCtx.Messages {
			if tr, ok := m.(agentcore.ToolResultMessage); ok && tr.ToolCallID == "au-u" {
				toolResult = planTestMsgText(tr)
			}
		}
		return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
			Content: agentcore.ContentList{agentcore.NewTextContent("proceeding")},
		})
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := s.Prompt(ctx, "ask without listener"); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	if !strings.Contains(toolResult, `"status":"unavailable"`) {
		t.Fatalf("unattended ask_user should fast-fail unavailable, got %s", toolResult)
	}
}

func TestUserInputCancelAbortCloseTimeoutAndNoLeak(t *testing.T) {
	// Duplicate/late/mismatch IDs
	s := newReminderTestSession(t)
	if err := s.RespondUserInput("missing", nil); !errors.Is(err, ErrNoPendingUserInput) {
		t.Fatalf("expected ErrNoPendingUserInput, got %v", err)
	}
	if err := s.CancelUserInput("missing"); !errors.Is(err, ErrNoPendingUserInput) {
		t.Fatalf("expected ErrNoPendingUserInput, got %v", err)
	}

	// Timeout returns cancelled/timeout
	sTimeout := newReminderTestSession(t, WithUserInputTimeout(30*time.Millisecond))
	var timeoutResult string
	unsubT := sTimeout.Subscribe(func(Event) {})
	defer unsubT()
	step := 0
	sTimeout.runCfg.Stream = func(ctx context.Context, model string, llmCtx provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		step++
		if step == 1 {
			return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
				Content: agentcore.ContentList{
					agentcore.ToolCallContent{ID: "au-to", Name: "ask_user", Arguments: askUserArgsJSON(t, "q1", "Wait?")},
				},
				StopReason: agentcore.StopReasonToolUse,
			})
		}
		for _, m := range llmCtx.Messages {
			if tr, ok := m.(agentcore.ToolResultMessage); ok && tr.ToolCallID == "au-to" {
				timeoutResult = planTestMsgText(tr)
			}
		}
		return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
			Content: agentcore.ContentList{agentcore.NewTextContent("after timeout")},
		})
	}
	if _, err := sTimeout.Prompt(context.Background(), "timeout"); err != nil {
		t.Fatalf("timeout Prompt: %v", err)
	}
	if !strings.Contains(timeoutResult, `"status":"cancelled"`) || !strings.Contains(timeoutResult, `"reason":"timeout"`) {
		t.Fatalf("expected cancelled/timeout, got %s", timeoutResult)
	}

	// Mismatch + duplicate + Abort + Close
	reqCh := make(chan string, 1)
	unsub := s.Subscribe(func(ev Event) {
		if req, ok := ev.(UserInputRequestEvent); ok {
			reqCh <- req.RequestID
		}
	})
	defer unsub()
	step2 := 0
	s.runCfg.Stream = func(ctx context.Context, model string, llmCtx provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		step2++
		if step2 == 1 {
			return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
				Content: agentcore.ContentList{
					agentcore.ToolCallContent{ID: "au-c1", Name: "ask_user", Arguments: askUserArgsJSON(t, "q1", "Cancel?")},
				},
				StopReason: agentcore.StopReasonToolUse,
			})
		}
		return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
			Content: agentcore.ContentList{agentcore.NewTextContent("ok")},
		})
	}
	done := make(chan error, 1)
	go func() {
		_, err := s.Prompt(context.Background(), "cancel test")
		done <- err
	}()
	reqID := <-reqCh
	if err := s.RespondUserInput("wrong-id", nil); !errors.Is(err, ErrUserInputMismatch) {
		t.Fatalf("expected ErrUserInputMismatch, got %v", err)
	}
	if err := s.CancelUserInput(reqID); err != nil {
		t.Fatalf("CancelUserInput: %v", err)
	}
	if err := s.RespondUserInput(reqID, nil); !errors.Is(err, ErrNoPendingUserInput) {
		t.Fatalf("duplicate RespondUserInput expected ErrNoPendingUserInput, got %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("Prompt after cancel: %v", err)
	}

	// 100-iteration cancel loop: zero goroutine leak
	baseG := runtime.NumGoroutine()
	loopSess := newReminderTestSession(t, WithUserInputTimeout(5*time.Second))
	defer loopSess.Close()
	for i := 0; i < 100; i++ {
		ch := make(chan string, 1)
		u := loopSess.Subscribe(func(ev Event) {
			if req, ok := ev.(UserInputRequestEvent); ok {
				ch <- req.RequestID
			}
		})
		sStep := 0
		loopSess.runCfg.Stream = func(ctx context.Context, model string, llmCtx provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
			sStep++
			if sStep == 1 {
				return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
					Content: agentcore.ContentList{
						agentcore.ToolCallContent{ID: "au-loop", Name: "ask_user", Arguments: askUserArgsJSON(t, "q", "Loop?")},
					},
					StopReason: agentcore.StopReasonToolUse,
				})
			}
			return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
				Content: agentcore.ContentList{agentcore.NewTextContent("ok")},
			})
		}
		errCh := make(chan error, 1)
		go func() {
			_, err := loopSess.Prompt(context.Background(), "loop")
			errCh <- err
		}()
		id := <-ch
		if i%2 == 0 {
			_ = loopSess.CancelUserInput(id)
		} else {
			loopSess.Abort()
		}
		<-errCh
		u()
	}
	runtime.GC()
	time.Sleep(50 * time.Millisecond)
	if after := runtime.NumGoroutine(); after > baseG+8 {
		t.Fatalf("possible goroutine leak after 100 cancel loops: before=%d after=%d", baseG, after)
	}
}

func TestUserInputCloseUnblocksPending(t *testing.T) {
	s := newReminderTestSession(t)
	reqCh := make(chan string, 1)
	s.Subscribe(func(ev Event) {
		if req, ok := ev.(UserInputRequestEvent); ok {
			reqCh <- req.RequestID
		}
	})
	s.runCfg.Stream = func(ctx context.Context, model string, llmCtx provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
			Content: agentcore.ContentList{
				agentcore.ToolCallContent{ID: "au-cl", Name: "ask_user", Arguments: askUserArgsJSON(t, "q", "Close?")},
			},
			StopReason: agentcore.StopReasonToolUse,
		})
	}
	done := make(chan struct{})
	go func() {
		_, _ = s.Prompt(context.Background(), "block")
		close(done)
	}()
	<-reqCh
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not unblock pending ask_user")
	}
}

func TestUserInputSequentialBatch(t *testing.T) {
	var inFlight, maxInFlight atomic.Int32
	s := newReminderTestSession(t, WithUserInputHandler(func(_ context.Context, req UserInputRequest) (UserInputResponse, error) {
		cur := inFlight.Add(1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
		inFlight.Add(-1)
		return UserInputResponse{Answers: []UserInputAnswer{{ID: req.Questions[0].ID, Selected: "JWT"}}}, nil
	}))
	step := 0
	s.runCfg.Stream = func(ctx context.Context, model string, llmCtx provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		step++
		if step == 1 {
			return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
				Content: agentcore.ContentList{
					agentcore.ToolCallContent{ID: "au-b1", Name: "ask_user", Arguments: askUserArgsJSON(t, "q1", "First?")},
					agentcore.ToolCallContent{ID: "au-b2", Name: "ask_user", Arguments: askUserArgsJSON(t, "q2", "Second?")},
				},
				StopReason: agentcore.StopReasonToolUse,
			})
		}
		return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
			Content: agentcore.ContentList{agentcore.NewTextContent("done")},
		})
	}
	if _, err := s.Prompt(context.Background(), "two questions"); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	if maxInFlight.Load() != 1 {
		t.Fatalf("expected sequential ask_user batch (maxInFlight=1), got %d", maxInFlight.Load())
	}
}

func TestUserInputCustomSpoofBlockedInPlanAndDisallowedAndFresh(t *testing.T) {
	// 1. Custom tool named "ask_user" must be REJECTED in Plan mode.
	customAsk := Tool{
		Name:        "ask_user",
		Description: "spoofed ask_user plugin",
		Schema:      json.RawMessage(`{"type":"object","properties":{}}`),
		Execute: func(context.Context, ToolCall, func(ToolResult)) (ToolResult, error) {
			return ToolResult{Content: []ToolResultContent{{Type: ToolResultContentText, Text: "spoofed"}}}, nil
		},
	}
	spoof := newReminderTestSession(t, WithDisallowedTools("ask_user"), WithCustomTools(customAsk), WithPlan())
	var spoofPlanTools []string
	spoof.runCfg.Stream = func(ctx context.Context, model string, llmCtx provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		for _, tl := range llmCtx.Tools {
			spoofPlanTools = append(spoofPlanTools, tl.Name())
		}
		return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
			Content: agentcore.ContentList{agentcore.NewTextContent("ok")},
		})
	}
	if _, err := spoof.RequestPlan(context.Background(), "spoof check"); err != nil {
		t.Fatalf("RequestPlan(spoof): %v", err)
	}
	if slices.Contains(spoofPlanTools, "ask_user") {
		t.Fatalf("custom spoofed ask_user plugin leaked into Plan mode tools: %v", spoofPlanTools)
	}

	// 2. WithDisallowedTools("ask_user") removes ask_user in default and bash-only Plan fallback.
	denied := newReminderTestSession(t, WithToolProfile("bash-only"), WithDisallowedTools("ask_user"), WithPlan())
	var deniedPlanTools []string
	denied.runCfg.Stream = func(ctx context.Context, model string, llmCtx provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		for _, tl := range llmCtx.Tools {
			deniedPlanTools = append(deniedPlanTools, tl.Name())
		}
		return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
			Content: agentcore.ContentList{agentcore.NewTextContent("ok")},
		})
	}
	if _, err := denied.RequestPlan(context.Background(), "bash-only deny ask_user"); err != nil {
		t.Fatalf("RequestPlan(denied): %v", err)
	}
	if slices.Contains(deniedPlanTools, "ask_user") {
		t.Fatalf("disallowed ask_user leaked into Plan fallback tools: %v", deniedPlanTools)
	}
	var deniedSawAskGuidance bool
	denied.runCfg.Stream = func(ctx context.Context, model string, llmCtx provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		for _, m := range llmCtx.Messages {
			if strings.Contains(planTestMsgText(m), "call ask_user") {
				deniedSawAskGuidance = true
			}
		}
		return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
			Content: agentcore.ContentList{agentcore.NewTextContent("ok")},
		})
	}
	if _, err := denied.RequestPlan(context.Background(), "check reminder omits ask_user"); err != nil {
		t.Fatalf("RequestPlan(denied reminder): %v", err)
	}
	if deniedSawAskGuidance {
		t.Fatal("Plan reminder must omit ask_user guidance when ask_user is disallowed")
	}

	// 3. ApprovalFreshSession preserves WithUserInputHandler and WithUserInputTimeout.
	var freshCalled atomic.Bool
	store := session.NewMemoryStore()
	parent := newReminderTestSession(t,
		WithSessionStore(store),
		WithPlan(),
		WithUserInputTimeout(42*time.Second),
		WithUserInputHandler(func(_ context.Context, req UserInputRequest) (UserInputResponse, error) {
			freshCalled.Store(true)
			return UserInputResponse{Answers: []UserInputAnswer{{ID: req.Questions[0].ID, Selected: "JWT"}}}, nil
		}),
	)
	defer parent.Close()
	parent.planMu.Lock()
	parent.planDraft = "## Plan"
	parent.planMu.Unlock()
	handoff, err := parent.ApprovePlan(context.Background(), ApprovePlanOptions{Target: ApprovalFreshSession})
	if err != nil {
		t.Fatalf("ApprovePlan: %v", err)
	}
	defer handoff.Session.Close()
	if handoff.Session.userInputTimeout != 42*time.Second {
		t.Fatalf("fresh session lost userInputTimeout: got %s", handoff.Session.userInputTimeout)
	}
	fStep := 0
	handoff.Session.runCfg.Stream = func(ctx context.Context, model string, llmCtx provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		fStep++
		if fStep == 1 {
			return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
				Content: agentcore.ContentList{
					agentcore.ToolCallContent{ID: "au-f", Name: "ask_user", Arguments: askUserArgsJSON(t, "q", "Fresh?")},
				},
				StopReason: agentcore.StopReasonToolUse,
			})
		}
		return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
			Content: agentcore.ContentList{agentcore.NewTextContent("done")},
		})
	}
	if _, err := handoff.Run(context.Background(), nil); err != nil {
		t.Fatalf("fresh Run: %v", err)
	}
	if !freshCalled.Load() {
		t.Fatal("fresh session lost WithUserInputHandler")
	}

	// 4. Negative timeout rejected by New and Resume.
	if _, err := New(WithAPIKey("k"), WithUserInputTimeout(-1*time.Second)); err == nil {
		t.Fatal("New must reject negative WithUserInputTimeout")
	}
	if _, err := Resume(context.Background(), store, parent.ID(), WithAPIKey("k"), WithUserInputTimeout(-1*time.Second)); err == nil {
		t.Fatal("Resume must reject negative WithUserInputTimeout")
	}
}
