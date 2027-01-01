package agenttool

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
)

// fixedSchedule builds a scheduler pinned to a fixed wall clock so due-ness is
// deterministic.
func fixedSchedule(t0 time.Time) *Schedule {
	s := NewSchedule()
	s.Now = func() time.Time { return t0 }
	return s
}

// execCreate runs schedule_create with raw JSON arguments and returns the
// result text and error.
func execCreate(t *testing.T, s *Schedule, args string) (string, error) {
	t.Helper()
	res, err := (&scheduleCreateTool{sched: s}).Execute(context.Background(), "call-1", json.RawMessage(args), nil)
	if err != nil {
		return "", err
	}
	return agentcore.ContentToText(res.Content), nil
}

// TestScheduleCreateParseTargets exercises the strict time-parsing rules of
// schedule_create: RFC 3339 with Z or numeric offset, the date/time/time_zone
// triple against UTC or IANA zones, DST gap rejection, fall-back overlap
// resolution to the first instant, and the interval floor (issue #565).
func TestScheduleCreateParseTargets(t *testing.T) {
	t0 := time.Date(2026, 9, 12, 12, 0, 0, 0, time.UTC)
	s := fixedSchedule(t0)

	cases := []struct {
		name    string
		args    string
		wantErr string
	}{
		{name: "at with Z", args: `{"prompt":"p","at":"2026-09-12T12:00:00Z"}`},
		{name: "at with numeric offset", args: `{"prompt":"p","at":"2026-09-12T20:00:00+08:00"}`},
		{name: "triple with IANA zone", args: `{"prompt":"p","date":"2026-09-12","time":"20:00:00","time_zone":"Asia/Shanghai"}`},
		{name: "triple with UTC", args: `{"prompt":"p","date":"2026-09-12","time":"12:00","time_zone":"UTC"}`},
		{name: "interval at floor", args: `{"prompt":"p","every_seconds":300}`},
		{name: "at without zone", args: `{"prompt":"p","at":"2026-09-12T20:00:00"}`, wantErr: "RFC 3339"},
		{name: "at garbage", args: `{"prompt":"p","at":"tomorrow"}`, wantErr: "RFC 3339"},
		{name: "triple with Local", args: `{"prompt":"p","date":"2026-09-12","time":"12:00:00","time_zone":"Local"}`, wantErr: "IANA"},
		{name: "triple with unknown zone", args: `{"prompt":"p","date":"2026-09-12","time":"12:00:00","time_zone":"Mars/Olympus"}`, wantErr: "IANA"},
		{name: "triple missing time", args: `{"prompt":"p","date":"2026-09-12","time_zone":"UTC"}`, wantErr: "together"},
		{name: "dst spring-forward gap", args: `{"prompt":"p","date":"2026-03-08","time":"02:30:00","time_zone":"America/New_York"}`, wantErr: "DST gap"},
		{name: "dst fall-back overlap resolves", args: `{"prompt":"p","date":"2026-11-01","time":"01:30:00","time_zone":"America/New_York"}`},
		{name: "interval below floor", args: `{"prompt":"p","every_seconds":299}`, wantErr: "every_seconds"},
		{name: "interval negative", args: `{"prompt":"p","every_seconds":-5}`, wantErr: "positive"},
		{name: "at and interval mixed", args: `{"prompt":"p","at":"2026-09-12T12:00:00Z","every_seconds":300}`, wantErr: "exactly one"},
		{name: "no target", args: `{"prompt":"p"}`, wantErr: "required"},
		{name: "blank prompt", args: `{"prompt":"  ","at":"2026-09-12T12:00:00Z"}`, wantErr: "prompt"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			text, err := execCreate(t, s, tc.args)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error = %v, want it to contain %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Execute: %v", err)
			}
			if !strings.Contains(text, "session-local") {
				t.Errorf("result = %q, want it to mark session-local delivery", text)
			}
		})
	}

	// The fall-back overlap (2026-11-01 01:30 America/New_York) must resolve to
	// the first instant, which is EDT (UTC-4) => 05:30Z.
	s2 := fixedSchedule(t0)
	if _, err := execCreate(t, s2, `{"prompt":"overlap","date":"2026-11-01","time":"01:30:00","time_zone":"America/New_York"}`); err != nil {
		t.Fatalf("overlap create: %v", err)
	}
	got := s2.List()[0].At.UTC()
	if want := time.Date(2026, 11, 1, 5, 30, 0, 0, time.UTC); !got.Equal(want) {
		t.Errorf("overlap At = %s, want %s (first instant, EDT)", got, want)
	}
}

// TestScheduleCreateListDeleteFlow drives the three tools end to end over the
// store: create (one-shot and repeating), list with status, delete, and the
// unknown-id error.
func TestScheduleCreateListDeleteFlow(t *testing.T) {
	t0 := time.Date(2026, 9, 12, 12, 0, 0, 0, time.UTC)
	s := fixedSchedule(t0)
	list := &scheduleListTool{sched: s}
	del := &scheduleDeleteTool{sched: s}

	if _, err := execCreate(t, s, `{"prompt":"check deploy","at":"2026-09-12T13:00:00Z"}`); err != nil {
		t.Fatalf("create one-shot: %v", err)
	}
	if _, err := execCreate(t, s, `{"prompt":"standup","every_seconds":900}`); err != nil {
		t.Fatalf("create repeating: %v", err)
	}

	text, err := list.Execute(context.Background(), "call-2", json.RawMessage(`{}`), nil)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	out := agentcore.ContentToText(text.Content)
	for _, want := range []string{"sched-1", "scheduled", "one-shot", "sched-2", "repeating", "every 15m0s", "2026-09-12T12:15:00Z"} {
		if !strings.Contains(out, want) {
			t.Errorf("list output missing %q:\n%s", want, out)
		}
	}

	// Advance the clock past the one-shot target: it is overdue, then delivered.
	s.Now = func() time.Time { return t0.Add(2 * time.Hour) }
	text, _ = list.Execute(context.Background(), "call-3", json.RawMessage(`{}`), nil)
	if out = agentcore.ContentToText(text.Content); !strings.Contains(out, "overdue") {
		t.Errorf("list output should show overdue one-shot:\n%s", out)
	}

	// Every list line carries its own prompt, so the model can see what each
	// reminder is for (review finding: prompts must not be list-truncated).
	if !strings.Contains(out, "prompt: check deploy") || !strings.Contains(out, "prompt: standup") {
		t.Errorf("list output should carry each reminder's prompt:\n%s", out)
	}

	if _, err := execCreate(t, s, `{"prompt":"x","at":"2026-09-12T13:00:00Z"}`); err != nil {
		t.Fatalf("re-create: %v", err)
	}
	if !s.Delete("sched-1") {
		t.Fatal("Delete(sched-1) = false, want true")
	}
	if s.Delete("sched-1") {
		t.Fatal("double Delete(sched-1) = true, want false")
	}
	if _, err := del.Execute(context.Background(), "call-5", json.RawMessage(`{"id":"sched-999"}`), nil); err == nil {
		t.Fatal("delete unknown id succeeded, want error")
	}
}

// TestScheduleFollowUpDelivery verifies the delivery seam: one-shot reminders
// fire exactly once when due, repeating reminders re-arm on their interval,
// and multiple due reminders are returned in creation order (issue #565).
func TestScheduleFollowUpDelivery(t *testing.T) {
	t0 := time.Date(2026, 9, 12, 12, 0, 0, 0, time.UTC)
	s := fixedSchedule(t0)
	now := t0

	if _, err := s.Create("past due", &t0, 0); err != nil {
		t.Fatalf("create overdue: %v", err)
	}
	future := t0.Add(time.Hour)
	if _, err := s.Create("not yet", &future, 0); err != nil {
		t.Fatalf("create future: %v", err)
	}
	if _, err := s.Create("every five", nil, 5*time.Minute); err != nil {
		t.Fatalf("create repeating: %v", err)
	}

	// t0: only the overdue one-shot is due.
	msgs := s.FollowUpMessages(context.Background(), nil)
	if len(msgs) != 1 {
		t.Fatalf("delivery at t0 = %+v, want exactly the overdue one-shot", msgs)
	}
	if u, ok := msgs[0].(agentcore.UserMessage); !ok || agentcore.ContentToText(u.Content) != "past due" {
		t.Fatalf("delivery at t0 = %T %+v, want the overdue one-shot prompt", msgs[0], msgs[0])
	}

	// t0+5m: the repeating reminder is due; the delivered one-shot is not re-sent.
	now = t0.Add(5 * time.Minute)
	s.Now = func() time.Time { return now }
	msgs = s.FollowUpMessages(context.Background(), nil)
	if len(msgs) != 1 {
		t.Fatalf("delivery at t0+5m = %+v, want exactly the repeating reminder", msgs)
	}
	if u, ok := msgs[0].(agentcore.UserMessage); !ok || agentcore.ContentToText(u.Content) != "every five" {
		t.Fatalf("delivery at t0+5m = %T %+v, want the repeating prompt", msgs[0], msgs[0])
	}

	// t0+9m: interval has not elapsed again; nothing due.
	now = t0.Add(9 * time.Minute)
	msgs = s.FollowUpMessages(context.Background(), nil)
	if len(msgs) != 0 {
		t.Fatalf("delivery at t0+9m = %+v, want none", msgs)
	}

	// t0+10m: repeating fires again.
	now = t0.Add(10 * time.Minute)
	msgs = s.FollowUpMessages(context.Background(), nil)
	if len(msgs) != 1 {
		t.Fatalf("delivery at t0+10m = %+v, want the repeating reminder", msgs)
	}

	// The future one-shot never fired; the delivered one shows as delivered.
	listed := s.List()
	if listed[0].Status(now) != "delivered" {
		t.Errorf("one-shot status = %q, want delivered", listed[0].Status(now))
	}
	if listed[1].Status(now) != "scheduled" {
		t.Errorf("future one-shot status = %q, want scheduled", listed[1].Status(now))
	}
}

// TestScheduleConcurrentAccess hammers create/consult/delete from many
// goroutines to prove the store is race-free under -race (the executor may run
// schedule_* calls in a parallel batch while the loop delivers).
func TestScheduleConcurrentAccess(t *testing.T) {
	s := NewSchedule()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				at := time.Now().UTC()
				_, _ = s.Create("concurrent", &at, 0)
				_ = s.FollowUpMessages(context.Background(), nil)
				_ = s.List()
			}
		}()
	}
	wg.Wait()
}

func TestScheduleReset(t *testing.T) {
	var nilSched *Schedule
	nilSched.Reset()

	s := NewSchedule()
	at := time.Now().UTC().Add(time.Hour)
	r1, err := s.Create("r1", &at, 0)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	s.Reset()
	if got := s.List(); len(got) != 0 {
		t.Fatalf("expected 0 reminders after Reset, got %d", len(got))
	}
	r2, err := s.Create("r2", &at, 0)
	if err != nil {
		t.Fatalf("Create after Reset: %v", err)
	}
	if r2.ID == r1.ID || r2.ID != "sched-2" {
		t.Fatalf("expected monotonic ID sched-2 after Reset (prev %q), got %q", r1.ID, r2.ID)
	}
}

func TestScheduleExecutionModesAndMissingStore(t *testing.T) {
	for _, tool := range ScheduleTools(nil) {
		want := agentcore.ToolExecutionSequential
		if tool.Name() == "schedule_list" {
			want = agentcore.ToolExecutionParallel
		}
		if tool.ExecutionMode() != want {
			t.Errorf("%s: want %v", tool.Name(), want)
		}
		if _, err := tool.Execute(t.Context(), "id", json.RawMessage("{}"), nil); err == nil || !strings.Contains(err.Error(), "scheduler") {
			t.Errorf("%s: %v", tool.Name(), err)
		}
	}
}

func TestScheduleBatchWriteOrder(t *testing.T) {
	s := NewSchedule()
	reg := registerAll(t, ScheduleTools(s)...)
	calls := callsFor("schedule_create", "schedule_list", "schedule_delete")
	calls[0].Arguments = json.RawMessage(`{"prompt":"check","every_seconds":300}`)
	calls[2].Arguments = json.RawMessage(`{"id":"sched-1"}`)
	results, _ := ExecuteToolCalls(t.Context(), BatchConfig{ToolExecutorConfig: ToolExecutorConfig{Registry: reg}}, calls, nil)
	if !strings.Contains(textOf(results[1]), "sched-1") || len(s.List()) != 0 {
		t.Fatalf("out of order: %+v", results)
	}
}

func TestScheduleNextFireAndClaimDue(t *testing.T) {
	t0 := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	s := fixedSchedule(t0)

	if got := s.NextFire(); !got.IsZero() {
		t.Fatalf("empty NextFire = %v, want zero", got)
	}
	if got := s.ClaimDue(t0); got != nil {
		t.Fatalf("empty ClaimDue = %v, want nil", got)
	}

	tLater := t0.Add(10 * time.Minute)
	tSoon := t0.Add(2 * time.Minute)
	if _, err := s.Create("later", &tLater, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create("soon", &tSoon, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create("interval", nil, 5*time.Minute); err != nil {
		t.Fatal(err)
	}

	// NextFire is read-only and picks the earliest NextFireAt (2m one-shot).
	for i := 0; i < 2; i++ {
		if got := s.NextFire(); !got.Equal(tSoon) {
			t.Fatalf("NextFire = %v, want %v", got, tSoon)
		}
	}
	if got := s.ClaimDue(t0.Add(time.Minute)); got != nil {
		t.Fatalf("ClaimDue before due = %v, want nil", got)
	}

	got := s.ClaimDue(tSoon)
	if len(got) != 1 || got[0] != "soon" {
		t.Fatalf("ClaimDue(tSoon) = %v, want [soon]", got)
	}
	if again := s.ClaimDue(tSoon); again != nil {
		t.Fatalf("second ClaimDue must not redeliver one-shot, got %v", again)
	}

	// At t0+5m both interval (5m) and later (10m? no, later is 10m) — check interval.
	got = s.ClaimDue(t0.Add(5 * time.Minute))
	if len(got) != 1 || got[0] != "interval" {
		t.Fatalf("ClaimDue(t0+5m) = %v, want [interval]", got)
	}
	if nf := s.NextFire(); !nf.Equal(t0.Add(10 * time.Minute)) {
		// interval NextFireAt was reset to claim time (t0+5m) + 5m = t0+10m,
		// which ties with "later" at t0+10m.
		t.Fatalf("NextFire after interval claim = %v, want %v", nf, t0.Add(10*time.Minute))
	}

	s.Reset()
	if got := s.NextFire(); !got.IsZero() {
		t.Fatalf("NextFire after Reset = %v, want zero", got)
	}
}

func TestScheduleNilSafe(t *testing.T) {
	var s *Schedule
	s.SetIdleWakeup(true)
	if s.IdleWakeup() {
		t.Fatal("nil Schedule.IdleWakeup() = true, want false")
	}
	s.SetOnChange(func(ScheduleChange) {})
	if got := s.NextFire(); !got.IsZero() {
		t.Fatalf("nil NextFire = %v, want zero", got)
	}
	if got := s.ClaimDue(time.Now()); got != nil {
		t.Fatalf("nil ClaimDue = %v, want nil", got)
	}
	if prompts, next, count := s.ClaimDueSilent(time.Now()); prompts != nil || !next.IsZero() || count != 0 {
		t.Fatalf("nil ClaimDueSilent = (%v, %v, %d), want (nil, zero, 0)", prompts, next, count)
	}
	if msgs := s.FollowUpMessages(context.Background(), nil); msgs != nil {
		t.Fatalf("nil FollowUpMessages = %v, want nil", msgs)
	}
	if s.Delete("sched-1") {
		t.Fatal("nil Delete = true, want false")
	}
	if s.ResetSilent() {
		t.Fatal("nil ResetSilent = true, want false")
	}
	s.Reset()
}

func TestScheduleFollowUpMessagesRespectsCanceledContext(t *testing.T) {
	t0 := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	s := fixedSchedule(t0)
	due := t0.Add(-time.Second)
	if _, err := s.Create("do not swallow", &due, 0); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if msgs := s.FollowUpMessages(ctx, nil); msgs != nil {
		t.Fatalf("FollowUpMessages with canceled ctx = %v, want nil", msgs)
	}
	if nf := s.NextFire(); !nf.Equal(due) {
		t.Fatalf("reminder was consumed on canceled ctx: NextFire = %v, want %v", nf, due)
	}
	msgs := s.FollowUpMessages(context.Background(), nil)
	if len(msgs) != 1 || agentcore.ContentToText(msgs[0].(agentcore.UserMessage).Content) != "do not swallow" {
		t.Fatalf("expected reminder to remain deliverable after cancel, got %+v", msgs)
	}
}

func TestScheduleIdleWakeupDescriptionAndOutput(t *testing.T) {
	t0 := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	s := fixedSchedule(t0)
	tool := &scheduleCreateTool{sched: s}

	if s.IdleWakeup() {
		t.Fatal("default IdleWakeup() = true, want false")
	}
	descOff := tool.Description()
	if !strings.Contains(descOff, "does not automatically wake up while idle") {
		t.Fatalf("idleWakeup=false description should warn no idle wakeup, got %q", descOff)
	}
	outOff, err := execCreate(t, s, `{"prompt":"check","at":"2027-01-01T12:05:00Z"}`)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(outOff, "session-local") || !strings.Contains(outOff, "no idle wakeup") {
		t.Fatalf("idleWakeup=false output = %q, want session-local and no idle wakeup", outOff)
	}

	s.SetIdleWakeup(true)
	if !s.IdleWakeup() {
		t.Fatal("expected IdleWakeup() = true after SetIdleWakeup(true)")
	}
	descOn := tool.Description()
	if !strings.Contains(descOn, "Fires automatically when the session is idle") {
		t.Fatalf("idleWakeup=true description should advertise idle wakeup, got %q", descOn)
	}
	outOn, err := execCreate(t, s, `{"prompt":"check","at":"2027-01-01T12:06:00Z"}`)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(outOn, "session-local") || strings.Contains(outOn, "no idle wakeup") {
		t.Fatalf("idleWakeup=true output = %q, want session-local without warning", outOn)
	}
}

func TestScheduleOnChangeNotificationsAndReentrancy(t *testing.T) {
	t0 := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	s := fixedSchedule(t0)

	var (
		mu      sync.Mutex
		changes []ScheduleChange
	)
	s.SetOnChange(func(ch ScheduleChange) {
		// Re-entering read methods inside callback must never deadlock.
		_ = s.NextFire()
		_ = s.List()
		mu.Lock()
		changes = append(changes, ch)
		mu.Unlock()
	})

	at1 := t0.Add(2 * time.Minute)
	r1, err := s.Create("first", &at1, 0)
	if err != nil {
		t.Fatal(err)
	}
	at2 := t0.Add(5 * time.Minute)
	r2, err := s.Create("second", &at2, 0)
	if err != nil {
		t.Fatal(err)
	}
	// Missing delete must not notify.
	if s.Delete("does-not-exist") {
		t.Fatal("expected missing delete to return false")
	}
	if !s.Delete(r2.ID) {
		t.Fatal("expected existing delete to return true")
	}
	// Empty claim / FollowUp must not notify.
	if got := s.ClaimDue(t0); got != nil {
		t.Fatalf("expected nil claim before due, got %v", got)
	}
	if got := s.FollowUpMessages(context.Background(), nil); got != nil {
		t.Fatalf("expected nil follow-up before due, got %v", got)
	}
	// Due claim via FollowUpMessages notifies once.
	s.Now = func() time.Time { return at1 }
	if got := s.FollowUpMessages(context.Background(), nil); len(got) != 1 {
		t.Fatalf("expected 1 follow-up message, got %d", len(got))
	}
	// ClaimDue with another reminder notifies once.
	at3 := t0.Add(10 * time.Minute)
	if _, err := s.Create("third", &at3, 0); err != nil {
		t.Fatal(err)
	}
	if got := s.ClaimDue(at3); len(got) != 1 {
		t.Fatalf("expected 1 claimed prompt, got %d", len(got))
	}
	// Reset with existing (delivered) reminders notifies cleared once; second Reset is silent.
	s.Reset()
	s.Reset()

	mu.Lock()
	defer mu.Unlock()
	want := []ScheduleChange{
		{Action: "created", ReminderID: r1.ID, PendingCount: 1, NextFireAt: at1},
		{Action: "created", ReminderID: r2.ID, PendingCount: 2, NextFireAt: at1},
		{Action: "deleted", ReminderID: r2.ID, PendingCount: 1, NextFireAt: at1},
		{Action: "claimed", PendingCount: 0},
		{Action: "created", ReminderID: "sched-3", PendingCount: 1, NextFireAt: at3},
		{Action: "claimed", PendingCount: 0},
		{Action: "cleared", PendingCount: 0},
	}
	if len(changes) != len(want) {
		t.Fatalf("changes len = %d, want %d:\ngot:  %+v\nwant: %+v", len(changes), len(want), changes, want)
	}
	for i := range want {
		if changes[i].Action != want[i].Action ||
			changes[i].ReminderID != want[i].ReminderID ||
			changes[i].PendingCount != want[i].PendingCount ||
			!changes[i].NextFireAt.Equal(want[i].NextFireAt) {
			t.Fatalf("change[%d] = %+v, want %+v", i, changes[i], want[i])
		}
	}
}

func TestScheduleResetAndCreateAtomicity(t *testing.T) {
	t0 := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	at := t0.Add(time.Minute)

	for i := 0; i < 100; i++ {
		s := fixedSchedule(t0)
		var (
			cleared atomic.Bool
			wg      sync.WaitGroup
		)
		s.SetOnChange(func(ch ScheduleChange) {
			if ch.Action == "cleared" {
				cleared.Store(true)
			}
			// Re-entering read methods must stay deadlock-free.
			_ = s.NextFire()
			_ = s.List()
		})
		wg.Add(2)
		go func() {
			defer wg.Done()
			if _, err := s.Create("atomic", &at, 0); err != nil {
				t.Errorf("Create: %v", err)
			}
		}()
		go func() {
			defer wg.Done()
			s.Reset()
		}()
		wg.Wait()

		// Because Create and Reset are serialized by s.mu, if the reminder was
		// wiped by Reset, a "cleared" notification must be delivered.
		if len(s.List()) == 0 {
			deadline := time.Now().Add(2 * time.Second)
			for !cleared.Load() {
				if time.Now().After(deadline) {
					t.Fatalf("iteration %d: reminder was cleared without emitting cleared event", i)
				}
				time.Sleep(time.Millisecond)
			}
		}
	}
}

func TestScheduleNotificationOrderMatchesFinalState(t *testing.T) {
	t0 := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	at := t0.Add(time.Minute)

	// (a) Re-entrant Reset inside a "created" callback must deliver "created"
	// before "cleared" (never out of order).
	s := fixedSchedule(t0)
	var events []ScheduleChange
	s.SetOnChange(func(ch ScheduleChange) {
		events = append(events, ch)
		if ch.Action == "created" {
			s.Reset()
		}
	})
	if _, err := s.Create("trigger reset", &at, 0); err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 || events[0].Action != "created" || events[1].Action != "cleared" {
		t.Fatalf("re-entrant event order = %+v, want [created, cleared]", events)
	}

	// (b) Concurrent Create + Reset must always end with a notification whose
	// PendingCount/NextFireAt matches the actual final store state.
	for i := 0; i < 100; i++ {
		s2 := fixedSchedule(t0)
		var (
			mu   sync.Mutex
			last ScheduleChange
			seen bool
			wg   sync.WaitGroup
		)
		s2.SetOnChange(func(ch ScheduleChange) {
			mu.Lock()
			last = ch
			seen = true
			mu.Unlock()
		})
		wg.Add(2)
		go func() {
			defer wg.Done()
			if _, err := s2.Create("concurrent", &at, 0); err != nil {
				t.Errorf("Create: %v", err)
			}
		}()
		go func() {
			defer wg.Done()
			s2.Reset()
		}()
		wg.Wait()

		wantNext := s2.NextFire()
		wantCount := len(s2.List())
		deadline := time.Now().Add(2 * time.Second)
		for {
			mu.Lock()
			gotLast, gotSeen := last, seen
			mu.Unlock()
			if gotSeen && gotLast.PendingCount == wantCount && gotLast.NextFireAt.Equal(wantNext) {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("iteration %d: last event %+v (seen=%v) != final state (count=%d next=%v)",
					i, gotLast, gotSeen, wantCount, wantNext)
			}
			time.Sleep(time.Millisecond)
		}
	}
}
