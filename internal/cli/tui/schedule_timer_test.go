package tui

import (
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
)

func newScheduleTestModel(t *testing.T, now time.Time) (Model, *agenttool.Schedule, *[]string) {
	t.Helper()
	sched := agenttool.NewSchedule()
	sched.Now = func() time.Time { return now }
	m := NewModel(Options{})
	m.nowFn = func() time.Time { return now }
	m.session = &runSession{schedule: sched}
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
	// The not-yet-due path re-arms via withScheduleTimer with the advanced seq.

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
	sched.Reset()
	if m.armScheduleTimer() != nil {
		t.Fatal("expected nil timer after Reset")
	}
	m.resetTranscriptForSession()
	if !sched.NextFire().IsZero() {
		t.Fatal("expected schedule still empty")
	}
	_ = started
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
	m, _, started := newScheduleTestModel(t, now)
	m.queued = append(m.queued, queuedInput{raw: "/exit", expanded: "/exit", reminder: true})

	next, _ := m.dispatchQueued()
	m = next.(Model)
	if len(*started) != 1 || (*started)[0] != "/exit" {
		t.Fatalf("expected /exit reminder dispatched to startPrompt, got started=%v running=%v quitting=%v", *started, m.running, m.quitting)
	}
	if m.quitting {
		t.Fatal("reminder text /exit must not quit the TUI")
	}
}
