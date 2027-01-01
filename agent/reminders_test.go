package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
	"github.com/sparrow-agent/sparrow-agent/session"
)

func newReminderTestSession(t *testing.T, opts ...Option) *Session {
	t.Helper()
	t.Setenv("SPARROW_HOME", t.TempDir())
	base := []Option{
		WithModel("test-model"),
		WithBaseURL("http://127.0.0.1:1/v1"),
		WithProtocol("openai"),
		WithAPIKey("test-key"),
	}
	s, err := New(append(base, opts...)...)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func lastNonSystemUserMessage(msgs []agentcore.AgentMessage) (agentcore.UserMessage, bool) {
	for i := len(msgs) - 1; i >= 0; i-- {
		um, ok := msgs[i].(agentcore.UserMessage)
		if !ok {
			continue
		}
		if strings.HasPrefix(agentcore.ContentToText(um.Content), "<system-reminder>") {
			continue
		}
		return um, true
	}
	return agentcore.UserMessage{}, false
}

func emitScriptedStream(ctx context.Context, model string, msg agentcore.AssistantMessage) (*provider.AssistantMessageEventStream, error) {
	msg.RoleField = agentcore.RoleAssistant
	msg.Model = model
	if msg.StopReason == "" {
		msg.StopReason = agentcore.StopReasonEndTurn
	}
	stream := provider.NewAssistantMessageEventStream(4)
	go func() {
		_ = stream.Emit(ctx, provider.StreamStartEvent{Partial: agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Model: model}})
		_ = stream.Emit(ctx, provider.StreamDoneEvent{Message: msg})
		stream.SetResult(msg)
		stream.Close()
	}()
	return stream, nil
}

func findTool(t *testing.T, s *Session, name string) agentcore.AgentTool {
	t.Helper()
	for _, tl := range s.env.Tools {
		if tl.Name() == name {
			return tl
		}
	}
	t.Fatalf("tool %q not found in %v", name, s.ToolNames())
	return nil
}

func TestSessionRemindersDefaultActiveRunOnly(t *testing.T) {
	s := newReminderTestSession(t)
	if !slices.Contains(s.ToolNames(), "schedule_create") {
		t.Fatalf("expected default Session to keep schedule_create, got %v", s.ToolNames())
	}
	if s.env.Schedule == nil || s.env.Schedule.IdleWakeup() {
		t.Fatalf("expected default Session schedule IdleWakeup=false, got %v", s.env.Schedule)
	}
	desc := findTool(t, s, "schedule_create").Description()
	if !strings.Contains(desc, "does not automatically wake up while idle") {
		t.Fatalf("default schedule_create description should warn no idle wakeup, got %q", desc)
	}

	var calls atomic.Int32
	s.runCfg.Stream = func(ctx context.Context, model string, _ provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		calls.Add(1)
		return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
			Content: agentcore.ContentList{agentcore.NewTextContent("ok")},
		})
	}

	due := time.Now().UTC().Add(-time.Second)
	if _, err := s.env.Schedule.Create("past reminder", &due, 0); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	if got := calls.Load(); got != 0 {
		t.Fatalf("default Session must not make hidden background model calls while idle, got %d", got)
	}
}

func mustRawJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	return b
}

func TestSessionRemindersInvalidModeFailsFast(t *testing.T) {
	t.Setenv("SPARROW_HOME", t.TempDir())
	if _, err := New(
		WithModel("test-model"),
		WithBaseURL("http://127.0.0.1:1/v1"),
		WithProtocol("openai"),
		WithAPIKey("test-key"),
		WithSessionReminders(SessionReminderMode(99)),
	); err == nil {
		t.Fatal("expected New to reject invalid SessionReminderMode")
	}

	mem := session.NewMemoryStore()
	orig, err := New(
		WithModel("test-model"),
		WithBaseURL("http://127.0.0.1:1/v1"),
		WithProtocol("openai"),
		WithAPIKey("test-key"),
		WithSessionStore(mem),
		WithoutTools(),
	)
	if err != nil {
		t.Fatal(err)
	}
	id := orig.ID()
	_ = orig.Close()

	if _, err := Resume(context.Background(), mem, id,
		WithModel("test-model"),
		WithBaseURL("http://127.0.0.1:1/v1"),
		WithProtocol("openai"),
		WithAPIKey("test-key"),
		WithSessionReminders(SessionReminderMode(99)),
	); err == nil {
		t.Fatal("expected Resume to reject invalid SessionReminderMode")
	}
}

func TestSessionRemindersHostWakeupEndToEnd(t *testing.T) {
	t0 := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	s := newReminderTestSession(t, WithSessionReminders(SessionRemindersHostWakeup))
	s.env.Schedule.Now = func() time.Time { return t0 }

	desc := findTool(t, s, "schedule_create").Description()
	if !strings.Contains(desc, "Fires automatically when the session is idle") {
		t.Fatalf("HostWakeup description should advertise idle wakeup, got %q", desc)
	}

	var (
		mu     sync.Mutex
		events []ReminderUpdateEvent
	)
	unsub := s.Subscribe(func(ev Event) {
		if re, ok := ev.(ReminderUpdateEvent); ok {
			mu.Lock()
			events = append(events, re)
			mu.Unlock()
		}
	})
	defer unsub()

	tOneShot := t0.Add(2 * time.Minute)
	var callCount atomic.Int32
	var seenReminder atomic.Value
	s.runCfg.Stream = func(ctx context.Context, model string, llmCtx provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		n := callCount.Add(1)
		switch n {
		case 1:
			return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
				Content: agentcore.ContentList{
					agentcore.NewToolCallContent("tc-1", "schedule_create", mustRawJSON(t, map[string]any{
						"prompt": "check ci",
						"at":     tOneShot.Format(time.RFC3339),
					})),
					agentcore.NewToolCallContent("tc-2", "schedule_create", mustRawJSON(t, map[string]any{
						"prompt":        "heartbeat",
						"every_seconds": 300,
					})),
				},
			})
		case 2:
			return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
				Content: agentcore.ContentList{agentcore.NewTextContent("reminders set")},
			})
		default:
			if last, ok := lastNonSystemUserMessage(llmCtx.Messages); ok {
				seenReminder.Store(agentcore.ContentToText(last.Content))
			}
			return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
				Content: agentcore.ContentList{agentcore.NewTextContent("ci green")},
			})
		}
	}

	if _, err := s.Prompt(context.Background(), "set reminders"); err != nil {
		t.Fatalf("Prompt 1: %v", err)
	}
	if nf := s.NextReminderFire(); !nf.Equal(tOneShot) {
		t.Fatalf("NextReminderFire = %v, want %v", nf, tOneShot)
	}
	if due := s.ClaimDueReminders(t0.Add(time.Minute)); due != nil {
		t.Fatalf("ClaimDueReminders before due = %v, want nil", due)
	}

	due := s.ClaimDueReminders(tOneShot)
	if len(due) != 1 || due[0] != "check ci" {
		t.Fatalf("ClaimDueReminders(tOneShot) = %v, want [check ci]", due)
	}
	if again := s.ClaimDueReminders(tOneShot); again != nil {
		t.Fatalf("second ClaimDueReminders must return nil, got %v", again)
	}
	// Interval reminder remains pending at t0+5m.
	if nf := s.NextReminderFire(); !nf.Equal(t0.Add(5 * time.Minute)) {
		t.Fatalf("NextReminderFire after one-shot claim = %v, want %v", nf, t0.Add(5*time.Minute))
	}
	// Claiming interval advances NextReminderFire by 5m from claim time.
	claimAt := t0.Add(5 * time.Minute)
	if intDue := s.ClaimDueReminders(claimAt); len(intDue) != 1 || intDue[0] != "heartbeat" {
		t.Fatalf("ClaimDueReminders(5m) = %v, want [heartbeat]", intDue)
	}
	if nf := s.NextReminderFire(); !nf.Equal(claimAt.Add(5 * time.Minute)) {
		t.Fatalf("NextReminderFire after interval claim = %v, want %v", nf, claimAt.Add(5*time.Minute))
	}

	reply, err := s.StreamEvents(context.Background(), due[0], nil)
	if err != nil || reply != "ci green" {
		t.Fatalf("StreamEvents(reminder) = (%q, %v), want (\"ci green\", nil)", reply, err)
	}
	if got, _ := seenReminder.Load().(string); got != "check ci" {
		t.Fatalf("model saw %q, want %q", got, "check ci")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(events) != 4 {
		t.Fatalf("events len = %d, want 4: %+v", len(events), events)
	}
	if events[0].Action != "created" || events[0].PendingCount != 1 || !events[0].NextFireAt.Equal(tOneShot) {
		t.Fatalf("event[0] = %+v", events[0])
	}
	if events[1].Action != "created" || events[1].PendingCount != 2 {
		t.Fatalf("event[1] = %+v", events[1])
	}
	if events[2].Action != "claimed" || events[2].PendingCount != 1 || !events[2].NextFireAt.Equal(t0.Add(5*time.Minute)) {
		t.Fatalf("event[2] = %+v", events[2])
	}
	if events[3].Action != "claimed" || events[3].PendingCount != 1 || !events[3].NextFireAt.Equal(claimAt.Add(5*time.Minute)) {
		t.Fatalf("event[3] = %+v", events[3])
	}
}

func TestSessionRemindersBusyIdleDedupAndRace(t *testing.T) {
	t0 := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	s := newReminderTestSession(t, WithSessionReminders(SessionRemindersHostWakeup))
	s.env.Schedule.Now = func() time.Time { return t0 }

	due := t0.Add(-time.Second)
	if _, err := s.env.Schedule.Create("busy reminder", &due, 0); err != nil {
		t.Fatal(err)
	}

	inStream := make(chan struct{})
	release := make(chan struct{})
	var (
		turnCount atomic.Int32
		seenMu    sync.Mutex
		seenMsgs  []string
	)
	s.runCfg.Stream = func(ctx context.Context, model string, llmCtx provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		n := turnCount.Add(1)
		if n == 1 {
			close(inStream)
			<-release
			return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
				Content: agentcore.ContentList{agentcore.NewTextContent("turn 1")},
			})
		}
		if last, ok := lastNonSystemUserMessage(llmCtx.Messages); ok {
			seenMu.Lock()
			seenMsgs = append(seenMsgs, agentcore.ContentToText(last.Content))
			seenMu.Unlock()
		}
		return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
			Content: agentcore.ContentList{agentcore.NewTextContent("turn 2")},
		})
	}

	done := make(chan error, 1)
	go func() {
		_, err := s.Prompt(context.Background(), "hello")
		done <- err
	}()
	<-inStream

	// ClaimDueReminders must return nil without consuming while busy.
	if got := s.ClaimDueReminders(t0); got != nil {
		t.Fatalf("ClaimDueReminders while busy = %v, want nil", got)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	// Delivered exactly once via GetFollowUpMessages; nothing left for idle claim.
	if got := s.ClaimDueReminders(t0); got != nil {
		t.Fatalf("ClaimDueReminders after busy delivery = %v, want nil", got)
	}
	seenMu.Lock()
	if len(seenMsgs) != 1 || seenMsgs[0] != "busy reminder" {
		t.Fatalf("expected busy reminder delivered exactly once, got %v", seenMsgs)
	}
	seenMu.Unlock()

	// Concurrent Prompt vs ClaimDueReminders stress under -race: each reminder
	// is delivered strictly once (either by FollowUpMessages or ClaimDueReminders).
	for i := 0; i < 10; i++ {
		at := t0.Add(-time.Millisecond)
		if _, err := s.env.Schedule.Create("race reminder", &at, 0); err != nil {
			t.Fatal(err)
		}
		var (
			wg          sync.WaitGroup
			deliveries  atomic.Int32
			raceTurnSeq atomic.Int32
		)
		s.runCfg.Stream = func(ctx context.Context, model string, llmCtx provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
			if raceTurnSeq.Add(1) > 1 {
				if last, ok := lastNonSystemUserMessage(llmCtx.Messages); ok && agentcore.ContentToText(last.Content) == "race reminder" {
					deliveries.Add(1)
				}
			}
			return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
				Content: agentcore.ContentList{agentcore.NewTextContent("ok")},
			})
		}

		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _ = s.Prompt(context.Background(), "go")
		}()
		go func() {
			defer wg.Done()
			if claimed := s.ClaimDueReminders(t0); len(claimed) > 0 {
				deliveries.Add(int32(len(claimed)))
			}
		}()
		wg.Wait()
		if got := deliveries.Load(); got != 1 {
			t.Fatalf("iteration %d: deliveries = %d, want 1", i, got)
		}
	}
}

func TestSessionRemindersAbortPreservesDueReminder(t *testing.T) {
	t0 := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	s := newReminderTestSession(t, WithSessionReminders(SessionRemindersHostWakeup))
	s.env.Schedule.Now = func() time.Time { return t0 }

	due := t0.Add(-time.Second)
	if _, err := s.env.Schedule.Create("survive abort", &due, 0); err != nil {
		t.Fatal(err)
	}

	started := make(chan struct{})
	s.runCfg.Stream = func(ctx context.Context, model string, _ provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		close(started)
		<-ctx.Done()
		return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
			StopReason: agentcore.StopReasonAborted,
		})
	}

	settled := make(chan AgentSettledEvent, 1)
	unsub := s.Subscribe(func(ev Event) {
		if se, ok := ev.(AgentSettledEvent); ok {
			settled <- se
		}
	})
	defer unsub()

	runDone := make(chan error, 1)
	go func() {
		_, err := s.Prompt(context.Background(), "abort me")
		runDone <- err
	}()
	<-started
	s.Abort()
	<-runDone
	<-settled

	if nf := s.NextReminderFire(); !nf.Equal(due) {
		t.Fatalf("NextReminderFire after Abort = %v, want %v", nf, due)
	}
	claimed := s.ClaimDueReminders(t0)
	if len(claimed) != 1 || claimed[0] != "survive abort" {
		t.Fatalf("ClaimDueReminders after Abort = %v, want [survive abort]", claimed)
	}
}

func TestSessionRemindersLifecycleResetAndClose(t *testing.T) {
	t0 := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	s := newReminderTestSession(t, WithSessionReminders(SessionRemindersHostWakeup))
	s.env.Schedule.Now = func() time.Time { return t0 }

	var (
		mu      sync.Mutex
		actions []string
	)
	s.Subscribe(func(ev Event) {
		if re, ok := ev.(ReminderUpdateEvent); ok {
			mu.Lock()
			actions = append(actions, re.Action)
			mu.Unlock()
		}
	})

	s.runCfg.Stream = func(ctx context.Context, model string, _ provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
			Content: agentcore.ContentList{agentcore.NewTextContent("hi")},
		})
	}
	if _, err := s.Prompt(context.Background(), "remember me"); err != nil {
		t.Fatal(err)
	}
	if len(s.agentCtx.Messages) == 0 {
		t.Fatal("expected conversation history")
	}

	at := t0.Add(time.Minute)
	if _, err := s.env.Schedule.Create("r1", &at, 0); err != nil {
		t.Fatal(err)
	}
	s.ResetReminders()
	s.ResetReminders() // second call must be a no-op
	if !s.NextReminderFire().IsZero() {
		t.Fatal("expected zero NextReminderFire after ResetReminders")
	}
	if len(s.agentCtx.Messages) == 0 {
		t.Fatal("ResetReminders must not wipe conversation history")
	}

	if _, err := s.env.Schedule.Create("r2", &at, 0); err != nil {
		t.Fatal(err)
	}
	s.Reset()
	if !s.NextReminderFire().IsZero() {
		t.Fatal("expected zero NextReminderFire after Reset")
	}
	if len(s.agentCtx.Messages) != 0 {
		t.Fatal("expected Reset to clear conversation history")
	}

	if _, err := s.env.Schedule.Create("r3", &at, 0); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if !s.NextReminderFire().IsZero() {
		t.Fatal("expected zero NextReminderFire after Close")
	}
	if got := s.ClaimDueReminders(at); got != nil {
		t.Fatalf("ClaimDueReminders after Close = %v, want nil", got)
	}
	s.ResetReminders()

	mu.Lock()
	defer mu.Unlock()
	want := []string{"created", "cleared", "created", "cleared", "created"}
	if !slices.Equal(actions, want) {
		t.Fatalf("actions = %v, want %v (Close must clear silently)", actions, want)
	}
}

func TestSessionRemindersSubscribeReentrancyNoDeadlock(t *testing.T) {
	t0 := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	s := newReminderTestSession(t, WithSessionReminders(SessionRemindersHostWakeup))
	s.env.Schedule.Now = func() time.Time { return t0 }

	done := make(chan struct{}, 1)
	s.Subscribe(func(ev Event) {
		if _, ok := ev.(ReminderUpdateEvent); ok {
			_ = s.NextReminderFire()
			_ = s.IsRunning()
			select {
			case done <- struct{}{}:
			default:
			}
		}
	})
	at := t0.Add(time.Minute)
	if _, err := s.env.Schedule.Create("reentrant", &at, 0); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for ReminderUpdateEvent")
	}
}

func TestSessionRemindersPlainTextSecurityBoundary(t *testing.T) {
	workspace := t.TempDir()
	outsideDir := t.TempDir()
	secretPath := filepath.Join(outsideDir, "secret.txt")
	if err := os.WriteFile(secretPath, []byte("TOP-SECRET-VALUE"), 0o600); err != nil {
		t.Fatal(err)
	}
	imgPath := filepath.Join(outsideDir, "secret.png")
	if err := os.WriteFile(imgPath, []byte("fake-png-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}

	s := newReminderTestSession(t,
		WithWorkingDir(workspace),
		WithSessionReminders(SessionRemindersHostWakeup),
	)
	t0 := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	s.env.Schedule.Now = func() time.Time { return t0 }
	due := t0.Add(-time.Second)
	rawPrompt := "/clear !echo pwn @" + secretPath + " @image:" + imgPath
	if _, err := s.env.Schedule.Create(rawPrompt, &due, 0); err != nil {
		t.Fatal(err)
	}

	claimed := s.ClaimDueReminders(t0)
	if len(claimed) != 1 || claimed[0] != rawPrompt {
		t.Fatalf("claimed = %v, want [%q]", claimed, rawPrompt)
	}

	var (
		turn    atomic.Int32
		got     agentcore.UserMessage
		readErr string
	)
	s.runCfg.Stream = func(ctx context.Context, model string, llmCtx provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		switch turn.Add(1) {
		case 1:
			got, _ = lastNonSystemUserMessage(llmCtx.Messages)
			return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
				Content: agentcore.ContentList{
					agentcore.NewToolCallContent("tc-read", "read", mustRawJSON(t, map[string]any{"path": secretPath})),
				},
			})
		default:
			if tr, ok := llmCtx.Messages[len(llmCtx.Messages)-1].(agentcore.ToolResultMessage); ok {
				readErr = agentcore.ContentToText(tr.Content)
			}
			return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
				Content: agentcore.ContentList{agentcore.NewTextContent("done")},
			})
		}
	}

	if _, err := s.StreamEvents(context.Background(), claimed[0], nil); err != nil {
		t.Fatalf("StreamEvents: %v", err)
	}
	if len(got.Content) != 1 {
		t.Fatalf("reminder content blocks = %d, want 1 plain text block: %+v", len(got.Content), got.Content)
	}
	tc, ok := got.Content[0].(agentcore.TextContent)
	if !ok || tc.Text != rawPrompt {
		t.Fatalf("reminder content = %+v, want raw text %q", got.Content[0], rawPrompt)
	}
	if strings.Contains(readErr, "TOP-SECRET-VALUE") {
		t.Fatalf("read tool bypassed workspace root after reminder: %q", readErr)
	}
}

func TestSessionRemindersDisabledModeAndResume(t *testing.T) {
	t.Run("disabled removes tools and scheduler", func(t *testing.T) {
		s := newReminderTestSession(t, WithSessionReminders(SessionRemindersDisabled))
		for _, name := range []string{"schedule_create", "schedule_list", "schedule_delete"} {
			if slices.Contains(s.ToolNames(), name) {
				t.Fatalf("expected %q removed under SessionRemindersDisabled, got %v", name, s.ToolNames())
			}
		}
		if s.env.Schedule != nil {
			t.Fatal("expected env.Schedule to be nil under SessionRemindersDisabled")
		}
		if !s.NextReminderFire().IsZero() {
			t.Fatal("expected zero NextReminderFire when disabled")
		}
		if got := s.ClaimDueReminders(time.Now()); got != nil {
			t.Fatalf("expected nil ClaimDueReminders when disabled, got %v", got)
		}
	})

	t.Run("compatible with WithoutTools and WithDisallowedTools", func(t *testing.T) {
		_ = newReminderTestSession(t, WithoutTools(), WithSessionReminders(SessionRemindersDisabled))
		s2 := newReminderTestSession(t, WithDisallowedTools("schedule_create"), WithSessionReminders(SessionRemindersDisabled))
		if slices.Contains(s2.ToolNames(), "schedule_list") || slices.Contains(s2.ToolNames(), "schedule_delete") {
			t.Fatalf("expected all schedule tools removed, got %v", s2.ToolNames())
		}
	})

	t.Run("resume disabled narrows without widening and SwitchLeaf cannot restore", func(t *testing.T) {
		t.Setenv("SPARROW_HOME", t.TempDir())
		mem := session.NewMemoryStore()
		orig, err := New(
			WithModel("test-model"),
			WithBaseURL("http://127.0.0.1:1/v1"),
			WithProtocol("openai"),
			WithAPIKey("test-key"),
			WithSessionStore(mem),
			WithTools("read", "schedule_create", "schedule_list", "schedule_delete"),
		)
		if err != nil {
			t.Fatal(err)
		}
		orig.runCfg.Stream = func(ctx context.Context, model string, _ provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
			return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
				Content: agentcore.ContentList{agentcore.NewTextContent("saved")},
			})
		}
		if _, err := orig.Prompt(context.Background(), "hello"); err != nil {
			t.Fatal(err)
		}
		id := orig.ID()
		leaf := orig.LeafID()
		_ = orig.Close()

		resumed, err := Resume(context.Background(), mem, id,
			WithModel("test-model"),
			WithBaseURL("http://127.0.0.1:1/v1"),
			WithProtocol("openai"),
			WithAPIKey("test-key"),
			WithSessionReminders(SessionRemindersDisabled),
		)
		if err != nil {
			t.Fatalf("Resume disabled: %v", err)
		}
		defer resumed.Close()
		if got := strings.Join(resumed.ToolNames(), ","); got != "read" {
			t.Fatalf("Resume disabled ToolNames = %q, want %q", got, "read")
		}
		if err := resumed.SwitchLeaf(context.Background(), leaf); err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(resumed.ToolNames(), ","); got != "read" {
			t.Fatalf("SwitchLeaf must not restore schedule tools, got %q", got)
		}

		// Resume with HostWakeup enables IdleWakeup and wires OnChange.
		resumedWake, err := Resume(context.Background(), mem, id,
			WithModel("test-model"),
			WithBaseURL("http://127.0.0.1:1/v1"),
			WithProtocol("openai"),
			WithAPIKey("test-key"),
			WithSessionReminders(SessionRemindersHostWakeup),
		)
		if err != nil {
			t.Fatalf("Resume host wakeup: %v", err)
		}
		defer resumedWake.Close()
		if resumedWake.env.Schedule == nil || !resumedWake.env.Schedule.IdleWakeup() {
			t.Fatal("expected Resume HostWakeup to enable IdleWakeup")
		}
		gotEv := make(chan ReminderUpdateEvent, 1)
		resumedWake.Subscribe(func(ev Event) {
			if re, ok := ev.(ReminderUpdateEvent); ok {
				gotEv <- re
			}
		})
		at := time.Now().UTC().Add(time.Minute)
		if _, err := resumedWake.env.Schedule.Create("after resume", &at, 0); err != nil {
			t.Fatal(err)
		}
		select {
		case re := <-gotEv:
			if re.Action != "created" {
				t.Fatalf("got action %q, want created", re.Action)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for ReminderUpdateEvent after Resume")
		}
	})

	t.Run("coding profile plus SetTools enables reminders cleanly", func(t *testing.T) {
		s := newReminderTestSession(t, WithToolProfile("coding"), WithSessionReminders(SessionRemindersHostWakeup))
		if err := s.SetTools("+schedule_create", "+schedule_list", "+schedule_delete"); err != nil {
			t.Fatalf("SetTools: %v", err)
		}
		tool := findTool(t, s, "schedule_create")
		t0 := time.Now().UTC().Truncate(time.Second)
		s.env.Schedule.Now = func() time.Time { return t0 }
		at := t0.Add(2 * time.Minute)
		args, _ := json.Marshal(map[string]any{"prompt": "later", "at": at.Format(time.RFC3339)})
		if _, err := tool.Execute(context.Background(), "call-1", args, nil); err != nil {
			t.Fatalf("schedule_create execute: %v", err)
		}
		if nf := s.NextReminderFire(); !nf.Equal(at) {
			t.Fatalf("NextReminderFire = %v, want %v", nf, at)
		}
		if due := s.ClaimDueReminders(at); len(due) != 1 || due[0] != "later" {
			t.Fatalf("ClaimDueReminders = %v, want [later]", due)
		}
	})
}
