package repl

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
	"github.com/sparrow-agent/sparrow-agent/internal/cli"
	"github.com/sparrow-agent/sparrow-agent/internal/runtime"
	"github.com/sparrow-agent/sparrow-agent/internal/session"
)

func TestREPLClearAndNewResetSessionAndState(t *testing.T) {
	p := &replProvider{reply: "ok"}
	deps, store := newTestDeps(t, p)
	origID := deps.header.ID
	deps.baseSysPrompt = "base-sys"
	deps.agentCtx.SystemPrompt = "custom-sys"
	deps.agentCtx.Messages = agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("hi")}},
		agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewTextContent("hello")}},
	}
	deps.telemetry = cli.NewTelemetryHolder()
	deps.telemetry.Fold(agentcore.TelemetryEvent{ContextTokens: 42})
	deps.snap = agenttool.NewFileSnapshotRecorder()
	deps.snap.Record(filepath.Join(t.TempDir(), "a.txt"))
	deps.snap.Commit("leaf0", "edit")
	deps.goal = agenttool.NewGoalState()
	deps.goal.Start("g1", "do stuff", 0)
	deps.schedule = agenttool.NewSchedule()
	at := time.Now().UTC().Add(time.Hour)
	if _, err := deps.schedule.Create("stale reminder", &at, 0); err != nil {
		t.Fatalf("schedule.Create: %v", err)
	}
	deps.reminders = runtime.NewReminderRegistry(runtime.NewOneShotReminder("session-start", "old ctx"))

	var out bytes.Buffer
	if err := runREPL(strings.NewReader("/clear\n/new\n/exit\n"), &out, deps); err != nil {
		t.Fatalf("runREPL: %v", err)
	}
	got := out.String()
	if !strings.Contains(got, "cleared conversation — started new session ") {
		t.Fatalf("missing clear message:\n%s", got)
	}
	if strings.Count(got, "cleared conversation — started new session ") != 2 {
		t.Fatalf("expected both /clear and /new to clear:\n%s", got)
	}
	// Previous session persisted on /clear.
	_, msgs, err := store.Load(origID)
	if err != nil {
		t.Fatalf("previous session not saved: %v", err)
	}
	if len(msgs) != 2 {
		t.Fatalf("saved messages = %d, want 2", len(msgs))
	}
	if len(deps.snap.Points()) != 0 {
		t.Fatalf("expected rewind snapshots reset, got %d", len(deps.snap.Points()))
	}
	if deps.goal.Snapshot().Status != agenttool.GoalIdle {
		t.Fatalf("expected goal cleared, got %q", deps.goal.Snapshot().Status)
	}
	if deps.telemetry.HasTelemetry() {
		t.Fatalf("expected telemetry reset")
	}
	if len(deps.schedule.List()) != 0 {
		t.Fatalf("expected schedule reset, got %d", len(deps.schedule.List()))
	}
	if !deps.reminders.Empty() {
		t.Fatalf("expected stale one-shot reminder dropped on /clear")
	}
}

func TestREPLResumeListAndTargetsAndReplay(t *testing.T) {
	p := &replProvider{reply: "ok"}
	deps, store := newTestDeps(t, p)
	dir := t.TempDir()
	otherDir := t.TempDir()
	deps.cwd = dir
	base := time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)

	save := func(id, title, model, cwd, u, a string, ts time.Time) {
		h := session.SessionHeader{
			ID:        id,
			Title:     title,
			Model:     model,
			Provider:  "faux",
			Cwd:       cwd,
			CreatedAt: ts,
			UpdatedAt: ts,
		}
		msgs := agentcore.MessageList{
			agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent(u)}},
			agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewTextContent(a)}},
		}
		if err := store.Save(h, msgs); err != nil {
			t.Fatalf("Save(%s): %v", id, err)
		}
	}

	save("20261222-090001-aa01", "First task", "m1", dir, "u1", "a1", base.Add(1*time.Minute))
	save("20261222-090002-aa02", "Second task", "m1", dir, "u2", "a2", base.Add(2*time.Minute))
	save("20261222-090003-bb03", "Other proj", "m2", otherDir, "u3", "a3", base.Add(3*time.Minute))

	var out bytes.Buffer
	script := strings.Join([]string{
		"/resume",
		"/resume 2",
		"/resume --all",
		"/resume 99",
		"/resume 1",
		"/resume last",
		"/resume 20261222-090003",
		"/resume First",
		"/resume task",
		"/resume nonexistent-xyz",
		"/exit",
	}, "\n") + "\n"
	if err := runREPL(strings.NewReader(script), &out, deps); err != nil {
		t.Fatalf("runREPL: %v", err)
	}
	got := out.String()
	for _, want := range []string{
		"recent sessions (this dir",
		"recent sessions (all projects",
		"resumed session 20261222-090001-aa01 (2 messages)",
		"resumed session 20261222-090003-bb03 (2 messages)",
		"invalid selection \"99\"",
		"resumed session 20261222-090002-aa02 (2 messages)",
		"> u1",
		"a1",
		"> u2",
		"a2",
		"> u3",
		"a3",
		`multiple sessions match "task"`,
		`no session matching "nonexistent-xyz"`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("output missing %q:\n%s", want, got)
		}
	}
}

func TestREPLRenameAndSessionTitle(t *testing.T) {
	p := &replProvider{reply: "ok"}
	deps, store := newTestDeps(t, p)

	var out bytes.Buffer
	script := "/rename\n/rename My Cool Session\n/rename\n/session\nhello\n/rename Final Title\n/exit\n"
	if err := runREPL(strings.NewReader(script), &out, deps); err != nil {
		t.Fatalf("runREPL: %v", err)
	}
	got := out.String()
	for _, want := range []string{
		"usage: /rename <title>",
		"session renamed to: My Cool Session",
		"session title: My Cool Session",
		"title:        My Cool Session",
		"session renamed to: Final Title",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("output missing %q:\n%s", want, got)
		}
	}
	loaded, _, err := store.Load(deps.header.ID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if loaded.Title != "Final Title" {
		t.Fatalf("persisted title = %q, want Final Title", loaded.Title)
	}
}
