package tui

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
	"github.com/sparrow-agent/sparrow-agent/internal/cli"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
)

type noopStreamProvider struct{}

func (noopStreamProvider) Name() string { return "faux" }
func (noopStreamProvider) Models() []provider.Model {
	return []provider.Model{{Provider: "faux", ID: "faux"}}
}
func (noopStreamProvider) StreamCompletion(ctx context.Context, _ provider.CompletionRequest) (*provider.AssistantMessageEventStream, error) {
	final := agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, StopReason: agentcore.StopReasonEndTurn}
	s := provider.NewAssistantMessageEventStream(0)
	go func() {
		_ = s.Emit(ctx, provider.StreamStartEvent{Partial: agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant}})
		_ = s.Emit(ctx, provider.StreamDoneEvent{Message: final})
		s.Close()
	}()
	return s, nil
}

func newScheduleTestModel(t *testing.T, now time.Time) (Model, *agenttool.Schedule, *[]string) {
	t.Helper()
	sched := agenttool.NewSchedule()
	sched.Now = func() time.Time { return now }
	m := NewModel(Options{})
	m.nowFn = func() time.Time { return now }
	m.session = &runSession{
		schedule: sched,
		agentCtx: &agentcore.AgentContext{},
	}
	started := []string{}
	m.startRunFn = func(prompt string) (chan tea.Msg, tea.Cmd) {
		started = append(started, prompt)
		return make(chan tea.Msg, 1), nil
	}
	return m, sched, &started
}

func TestScheduleTimerIdleFiresDueReminders(t *testing.T) {
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	m, sched, started := newScheduleTestModel(t, now)

	// Not yet due: armScheduleTimer arms, tick at before-due must not start run.
	at1 := now.Add(50 * time.Millisecond)
	if _, err := sched.Create("check ci", &at1, 0); err != nil {
		t.Fatal(err)
	}
	if cmd := m.armScheduleTimer(); cmd == nil {
		t.Fatal("expected non-nil timer cmd")
	}
	// Simulate not-yet-due tick (e.g. early wake or retry).
	next, _ := m.handleScheduleTick(scheduleTickMsg{seq: m.scheduleTimer.seq})
	m = next.(Model)
	if len(*started) != 0 || m.running {
		t.Fatalf("should not start before due: started=%v running=%v", *started, m.running)
	}

	// Advance clock past due and fire the current tick.
	m.nowFn = func() time.Time { return now.Add(time.Second) }
	next, _ = m.handleScheduleTick(scheduleTickMsg{seq: m.scheduleTimer.seq})
	m = next.(Model)
	if len(*started) != 1 || (*started)[0] != "check ci" {
		t.Fatalf("expected due reminder started, got %v", *started)
	}
	if !m.running {
		t.Fatal("expected model running after reminder starts a run")
	}
	// Reminder was claimed once; a stale tick afterwards is ignored.
	next, _ = m.handleScheduleTick(scheduleTickMsg{seq: m.scheduleTimer.seq})
	m = next.(Model)
	if len(*started) != 1 {
		t.Fatalf("reminder delivered twice: %v", *started)
	}
}

func TestScheduleTimerIgnoresStaleAndBusyTicks(t *testing.T) {
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	m, sched, started := newScheduleTestModel(t, now)
	past := now.Add(-time.Minute)
	if _, err := sched.Create("overdue", &past, 0); err != nil {
		t.Fatal(err)
	}
	_ = m.armScheduleTimer()
	staleSeq := m.scheduleTimer.seq
	m.invalidateScheduleTimer()
	next, _ := m.handleScheduleTick(scheduleTickMsg{seq: staleSeq})
	m = next.(Model)
	if len(*started) != 0 {
		t.Fatalf("stale tick started run: %v", *started)
	}

	// Busy model: tick does not start a concurrent run and leaves reminder unclaimed.
	_ = m.armScheduleTimer()
	m.running = true
	seq := m.scheduleTimer.seq
	next, cmd := m.handleScheduleTick(scheduleTickMsg{seq: seq})
	m = next.(Model)
	if len(*started) != 0 || cmd != nil {
		t.Fatalf("busy tick should not start run or retry loop: started=%v", *started)
	}
	if got := sched.ClaimDue(now); len(got) != 1 {
		t.Fatalf("busy tick must not consume reminder, got %v", got)
	}
}

func TestScheduleTimerModalDefersDelivery(t *testing.T) {
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	m, sched, started := newScheduleTestModel(t, now)
	past := now.Add(-time.Minute)
	if _, err := sched.Create("due", &past, 0); err != nil {
		t.Fatal(err)
	}
	m.picker.active = true
	_ = m.armScheduleTimer()
	next, cmd := m.handleScheduleTick(scheduleTickMsg{seq: m.scheduleTimer.seq})
	m = next.(Model)
	if len(*started) != 0 || cmd == nil {
		t.Fatalf("modal open should defer delivery with retry cmd, started=%v cmd=%v", *started, cmd)
	}
	if got := sched.ClaimDue(now); len(got) != 1 {
		t.Fatalf("modal defer must not consume reminder, got %v", got)
	}
}

func TestScheduleTimerDraftAndMenuDeferDelivery(t *testing.T) {
	cases := []struct {
		name  string
		setup func(*Model)
	}{
		{"draft text", func(m *Model) { m.input.SetValue("typing...") }},
		{"stashed paste", func(m *Model) { m.pastes[1] = "multi\nline" }},
		{"stashed image", func(m *Model) { m.images[1] = "/tmp/img.png" }},
		{"slash menu", func(m *Model) { m.menu.active = true }},
		{"file menu", func(m *Model) { m.fileMenu.active = true }},
		{"queued input", func(m *Model) { m.queued = []queuedInput{{raw: "user msg", expanded: "user msg"}} }},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
			m, sched, started := newScheduleTestModel(t, now)
			past := now.Add(-time.Minute)
			if _, err := sched.Create("due", &past, 0); err != nil {
				t.Fatal(err)
			}
			tc.setup(&m)
			_ = m.armScheduleTimer()
			next, cmd := m.handleScheduleTick(scheduleTickMsg{seq: m.scheduleTimer.seq})
			m = next.(Model)
			if len(*started) != 0 || cmd == nil {
				t.Fatalf("%s should defer delivery with retry cmd, started=%v cmd=%v", tc.name, *started, cmd)
			}
			if got := sched.ClaimDue(now); len(got) != 1 {
				t.Fatalf("%s defer must not consume reminder, got %v", tc.name, got)
			}
		})
	}
}

func TestScheduleTimerResetClearsPending(t *testing.T) {
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	m, sched, started := newScheduleTestModel(t, now)
	at := now.Add(time.Minute)
	if _, err := sched.Create("later", &at, 0); err != nil {
		t.Fatal(err)
	}
	if m.armScheduleTimer() == nil {
		t.Fatal("expected armed timer")
	}
	oldSeq := m.scheduleTimer.seq
	m.scheduleTimer.pending = []string{"stale pending"}

	m.resetTranscriptForSession()
	if m.scheduleTimer.seq == oldSeq {
		t.Fatal("expected resetTranscriptForSession to advance timer seq")
	}
	if len(m.scheduleTimer.pending) != 0 {
		t.Fatalf("expected pending reminders cleared, got %v", m.scheduleTimer.pending)
	}
	next, _ := m.handleScheduleTick(scheduleTickMsg{seq: oldSeq})
	m = next.(Model)
	if len(*started) != 0 {
		t.Fatalf("stale tick after reset must not start run, got %v", *started)
	}

	sched.Reset()
	if m.armScheduleTimer() != nil {
		t.Fatal("expected nil timer after Reset")
	}
	if !sched.NextFire().IsZero() {
		t.Fatal("expected schedule still empty")
	}
}

func TestScheduleTimerRearmedAfterBtwDone(t *testing.T) {
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	m, sched, _ := newScheduleTestModel(t, now)
	m.btw.active = true
	m.btw.loading = true
	m.btwSeq = 7

	// Side thread created a reminder before btwDoneMsg arrives.
	at := now.Add(time.Minute)
	if _, err := sched.Create("check later", &at, 0); err != nil {
		t.Fatal(err)
	}
	next, cmd := m.Update(btwDoneMsg{seq: 7, question: "q", answer: "a"})
	m = next.(Model)
	if cmd == nil {
		t.Fatal("expected schedule timer cmd after btwDoneMsg created a reminder")
	}
}

func TestScheduleReminderSlashTextDispatchedAsPrompt(t *testing.T) {
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	m, sched, started := newScheduleTestModel(t, now)
	past := now.Add(-time.Second)
	if _, err := sched.Create("/exit", &past, 0); err != nil {
		t.Fatal(err)
	}
	_ = m.armScheduleTimer()
	next, _ := m.handleScheduleTick(scheduleTickMsg{seq: m.scheduleTimer.seq})
	m = next.(Model)
	if len(*started) != 1 || (*started)[0] != "/exit" {
		t.Fatalf("expected /exit reminder dispatched via startReminderPrompt, got started=%v running=%v quitting=%v", *started, m.running, m.quitting)
	}
	if m.quitting {
		t.Fatal("reminder text /exit must not quit the TUI")
	}
}

func TestScheduleTimerMultipleDueIsolatedFromUserQueue(t *testing.T) {
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	m, sched, started := newScheduleTestModel(t, now)
	past1 := now.Add(-2 * time.Second)
	past2 := now.Add(-1 * time.Second)
	if _, err := sched.Create("first reminder", &past1, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := sched.Create("/exit", &past2, 0); err != nil {
		t.Fatal(err)
	}

	_ = m.armScheduleTimer()
	next, _ := m.handleScheduleTick(scheduleTickMsg{seq: m.scheduleTimer.seq})
	m = next.(Model)
	if len(*started) != 1 || (*started)[0] != "first reminder" {
		t.Fatalf("expected first reminder started, got %v", *started)
	}
	if len(m.queued) != 0 {
		t.Fatalf("remaining reminder must not be placed in user m.queued, got %+v", m.queued)
	}
	if len(m.scheduleTimer.pending) != 1 || m.scheduleTimer.pending[0] != "/exit" {
		t.Fatalf("expected second reminder isolated in scheduleTimer.pending, got %v", m.scheduleTimer.pending)
	}

	// Simulate Esc interrupt while first reminder runs: composer stays untouched.
	next, _ = m.handleEsc()
	m = next.(Model)
	if m.input.Value() != "" {
		t.Fatalf("Esc interrupt leaked reminder into composer: %q", m.input.Value())
	}

	// Simulate first reminder ending with an error: composer stays untouched,
	// and returning to idle re-arms timer for the pending reminder.
	next, cmd := m.Update(runEndMsg{err: context.Canceled})
	m = next.(Model)
	if m.input.Value() != "" {
		t.Fatalf("runEndMsg error leaked reminder into composer: %q", m.input.Value())
	}
	if cmd == nil {
		t.Fatal("expected timer re-armed for remaining pending reminder")
	}

	// Next tick fires the second reminder as plain prompt (never exits TUI).
	next, _ = m.handleScheduleTick(scheduleTickMsg{seq: m.scheduleTimer.seq})
	m = next.(Model)
	if len(*started) != 2 || (*started)[1] != "/exit" {
		t.Fatalf("expected second reminder fired as prompt, got %v", *started)
	}
	if m.quitting {
		t.Fatal("isolated /exit reminder must not quit the TUI")
	}
}

func TestScheduleTimerReminderSkipsReadRootExpansion(t *testing.T) {
	workspace := t.TempDir()
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("top-secret"), 0o600); err != nil {
		t.Fatal(err)
	}

	reg := agenttool.NewToolRegistry()
	readTool := &agenttool.ReadTool{Root: workspace}
	if err := reg.Register(readTool); err != nil {
		t.Fatal(err)
	}

	prompt := "check @" + outsideFile
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	sched := agenttool.NewSchedule()
	sched.Now = func() time.Time { return now }
	past := now.Add(-time.Second)
	if _, err := sched.Create(prompt, &past, 0); err != nil {
		t.Fatal(err)
	}

	s := &runSession{
		cwd:      workspace,
		reg:      reg,
		schedule: sched,
		agentCtx: &agentcore.AgentContext{Tools: reg.List()},
		live:     &cli.LiveConfig{Model: "faux", ProviderName: "faux", Provider: noopStreamProvider{}},
		creds:    cli.NewCredentialStore("faux", "", "", ""),
	}
	m := NewModel(Options{}).withSession(s, nil)
	m.nowFn = func() time.Time { return now }

	_ = m.armScheduleTimer()
	next, _ := m.handleScheduleTick(scheduleTickMsg{seq: m.scheduleTimer.seq})
	m = next.(Model)
	if m.runCh != nil {
		for msg := range m.runCh {
			if _, ok := msg.(runEndMsg); ok {
				break
			}
		}
	}
	if m.session.cancelRun != nil {
		m.session.cancelRun()
	}

	if roots := agenttool.CollectAllowedReadRoots(reg.List()); len(roots) != 0 {
		t.Fatalf("reminder must not expand AllowReadRoots, got %v", roots)
	}
	if len(s.agentCtx.Messages) < 1 {
		t.Fatalf("expected at least 1 message, got %d", len(s.agentCtx.Messages))
	}
	user, ok := s.agentCtx.Messages[0].(agentcore.UserMessage)
	if !ok {
		t.Fatalf("expected UserMessage, got %T", s.agentCtx.Messages[0])
	}
	gotText := agentcore.ContentToText(user.Content)
	if gotText != prompt {
		t.Fatalf("reminder text was rewritten:\ngot:  %q\nwant: %q", gotText, prompt)
	}
	if strings.Contains(gotText, "Referenced") {
		t.Fatalf("reminder must not append referenced-file hint: %q", gotText)
	}
}

func TestScheduleTimerEndToEndRunEndAndBusyDedup(t *testing.T) {
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	m, sched, started := newScheduleTestModel(t, now)

	// (a) A reminder scheduled for the future is armed when runEndMsg returns to idle,
	// and advancing the clock wakes a second run.
	at := now.Add(30 * time.Second)
	if _, err := sched.Create("follow up", &at, 0); err != nil {
		t.Fatal(err)
	}
	m.running = true
	next, cmd := m.Update(runEndMsg{})
	m = next.(Model)
	if m.running || cmd == nil {
		t.Fatalf("expected idle model with armed timer after runEndMsg, running=%v cmd=%v", m.running, cmd)
	}
	m.nowFn = func() time.Time { return at.Add(time.Second) }
	next, _ = m.handleScheduleTick(scheduleTickMsg{seq: m.scheduleTimer.seq})
	m = next.(Model)
	if len(*started) != 1 || (*started)[0] != "follow up" {
		t.Fatalf("expected second run started by timer, got %v", *started)
	}

	// (b) A reminder due while busy and claimed by FollowUpMessages is not
	// re-delivered when runEndMsg returns to idle.
	dueBusy := m.now().Add(-time.Second)
	if _, err := sched.Create("busy due", &dueBusy, 0); err != nil {
		t.Fatal(err)
	}
	sched.Now = m.now
	if msgs := sched.FollowUpMessages(context.Background(), nil); len(msgs) != 1 {
		t.Fatalf("expected FollowUpMessages to claim busy reminder once, got %d", len(msgs))
	}
	next, _ = m.Update(runEndMsg{})
	m = next.(Model)
	next, _ = m.handleScheduleTick(scheduleTickMsg{seq: m.scheduleTimer.seq})
	m = next.(Model)
	if len(*started) != 1 {
		t.Fatalf("busy-delivered reminder must not re-fire on idle, started=%v", *started)
	}
}

func TestScheduleTimerRunSessionEnablesIdleWakeup(t *testing.T) {
	sched := agenttool.NewSchedule()
	if sched.IdleWakeup() {
		t.Fatal("default Schedule.IdleWakeup() = true, want false")
	}
	s, _, err := newRunSessionWithStore(newTestStore(t), Options{
		Model:        "test-model",
		ProviderName: "test",
		Tools:        agenttool.ScheduleTools(sched),
	})
	if err != nil {
		t.Fatalf("newRunSessionWithStore: %v", err)
	}
	if s.schedule == nil || !s.schedule.IdleWakeup() {
		t.Fatalf("expected TUI runSession to enable IdleWakeup on schedule, got %v", s.schedule)
	}
}
