package tui

import (
	"context"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
	"github.com/sparrow-agent/sparrow-agent/internal/cli"
)

func drainActiveRun(t *testing.T, m Model) Model {
	t.Helper()
	for m.running {
		if m.runCh == nil {
			t.Fatal("m.running is true with nil runCh")
		}
		msg := <-m.runCh
		next, _ := m.Update(msg)
		m = next.(Model)
	}
	return m
}

func TestShellModeHighlightAndHints(t *testing.T) {
	newM := func() Model {
		m := NewModel(Options{})
		m.width = 80
		m.height = 24
		return m
	}

	m1 := typeInto(t, newM(), "!ls").(Model)
	if m1.input.shellMode != shellModeContext {
		t.Errorf("shellMode = %v, want shellModeContext", m1.input.shellMode)
	}
	if got := m1.effectiveStatusHint(); !strings.Contains(got, "added to context") {
		t.Errorf("status hint = %q, want context notice", got)
	}

	m2 := typeInto(t, newM(), "!!pwd").(Model)
	if m2.input.shellMode != shellModeLocal {
		t.Errorf("shellMode = %v, want shellModeLocal", m2.input.shellMode)
	}
	if got := m2.effectiveStatusHint(); !strings.Contains(got, "local only") {
		t.Errorf("status hint = %q, want local-only notice", got)
	}

	// Clearing with Ctrl+C resets shell mode.
	m3, _ := m2.Update(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl})
	if m3.(Model).input.shellMode != shellModeNone {
		t.Errorf("shellMode after Ctrl+C clear = %v, want shellModeNone", m3.(Model).input.shellMode)
	}
}

func TestTUIShellContextAndLocalExecution(t *testing.T) {
	store := newTestStore(t)
	s, history, err := newRunSessionWithStore(store, Options{Model: "test-model", ProviderName: "test"})
	if err != nil {
		t.Fatalf("newRunSessionWithStore: %v", err)
	}

	t.Run("single bang streams, supports Ctrl+O, injects and persists", func(t *testing.T) {
		m := newModelWithSession(Options{Model: "test-model"}, s, history)
		m.width = 80
		m.height = 24
		m.shellRunFn = func(ctx context.Context, cwd, command string, exclude bool, ch chan tea.Msg) {
			ch <- shellChunkMsg{chunk: "line1\nline2\n"}
			ch <- shellDoneMsg{
				res:     agenttool.ShellCommandResult{Command: command, Output: "line1\nline2\n", ExitCode: 0},
				exclude: exclude,
			}
		}

		m1 := typeInto(t, m, "!echo hi")
		submitted, _ := m1.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
		gm := submitted.(Model)
		if !gm.running || !gm.shellRunning {
			t.Fatalf("expected running && shellRunning after ! submit")
		}
		if gm.lastToolCard == nil || gm.lastToolCard.name != "!" {
			t.Fatalf("expected tool card named '!', got %+v", gm.lastToolCard)
		}

		// Pump first chunk and verify streaming update + Ctrl+O toggle.
		chunkMsg := <-gm.runCh
		next, _ := gm.Update(chunkMsg)
		gm = next.(Model)
		if gm.shellOutput != "line1\nline2\n" {
			t.Errorf("shellOutput = %q", gm.shellOutput)
		}
		if !gm.lastToolCard.expanded {
			t.Errorf("user-initiated shell card should start expanded to show live output")
		}
		toggled, _ := gm.Update(tea.KeyPressMsg{Code: 'o', Mod: tea.ModCtrl})
		gm = toggled.(Model)
		if gm.lastToolCard.expanded {
			t.Errorf("first Ctrl+O should collapse shell card")
		}
		toggled, _ = gm.Update(tea.KeyPressMsg{Code: 'o', Mod: tea.ModCtrl})
		gm = toggled.(Model)
		if !gm.lastToolCard.expanded {
			t.Errorf("second Ctrl+O should expand shell card again")
		}

		gm = drainActiveRun(t, gm)
		if gm.shellRunning || gm.running {
			t.Fatalf("expected idle after shellDoneMsg")
		}
		if gm.lastToolCard.state != cardSuccess {
			t.Errorf("card state = %v, want cardSuccess", gm.lastToolCard.state)
		}
		if len(s.agentCtx.Messages) != 1 {
			t.Fatalf("len(agentCtx.Messages) = %d, want 1", len(s.agentCtx.Messages))
		}
		txt := agentcore.ContentToText(s.agentCtx.Messages[0].(agentcore.UserMessage).Content)
		if !strings.Contains(txt, "<bash-input>\necho hi\n</bash-input>") {
			t.Errorf("unexpected context message: %q", txt)
		}
		_, persisted, _, _, err := store.LoadActiveBranchWithIDs(s.header.ID, "")
		if err != nil {
			t.Fatalf("LoadActiveBranchWithIDs: %v", err)
		}
		if len(persisted) != 1 {
			t.Errorf("persisted len = %d, want 1", len(persisted))
		}
	})

	t.Run("double bang excludes from context", func(t *testing.T) {
		beforeLen := len(s.agentCtx.Messages)
		m := newModelWithSession(Options{Model: "test-model"}, s, history)
		m.width = 80
		m.height = 24
		m.shellRunFn = func(ctx context.Context, cwd, command string, exclude bool, ch chan tea.Msg) {
			ch <- shellDoneMsg{
				res:     agenttool.ShellCommandResult{Command: command, Output: "secret\n", ExitCode: 0},
				exclude: exclude,
			}
		}
		m1 := typeInto(t, m, "!!echo secret")
		submitted, _ := m1.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
		gm := drainActiveRun(t, submitted.(Model))
		if len(s.agentCtx.Messages) != beforeLen {
			t.Errorf("!! should not append to agentCtx.Messages (len %d -> %d)", beforeLen, len(s.agentCtx.Messages))
		}
		rendered := gm.lastToolCard.render(gm.theme, 80)
		if !strings.Contains(rendered, "(excluded from context)") {
			t.Errorf("card missing excluded note: %q", rendered)
		}
	})
}

func TestTUIShellBareUsageCancelQueueAndRemoteGuard(t *testing.T) {
	t.Run("bare bang prints usage", func(t *testing.T) {
		m := NewModel(Options{})
		m1 := typeInto(t, m, "!")
		got, _ := m1.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
		gm := got.(Model)
		if gm.running {
			t.Fatal("bare ! must not start running")
		}
		joined := strings.Join(blockTexts(gm.transcript), "\n")
		if !strings.Contains(joined, cli.ShellCommandUsage) {
			t.Errorf("expected usage message in transcript, got %q", joined)
		}
	})

	t.Run("Esc cancels shellCancel without touching interruptFn", func(t *testing.T) {
		agentInterrupted := false
		m := NewModel(Options{})
		m.interruptFn = func() { agentInterrupted = true }
		m.shellRunFn = func(ctx context.Context, cwd, command string, exclude bool, ch chan tea.Msg) {
			<-ctx.Done()
			ch <- shellDoneMsg{
				res:     agenttool.ShellCommandResult{Command: command, ExitCode: -1, Canceled: true, Err: ctx.Err()},
				exclude: exclude,
			}
		}
		m1 := typeInto(t, m, "!sleep 10")
		submitted, _ := m1.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
		escRes, _ := submitted.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
		gm := drainActiveRun(t, escRes.(Model))
		if agentInterrupted {
			t.Fatal("Esc during shell command must not call agent interruptFn")
		}
		if gm.lastToolCard == nil || gm.lastToolCard.state != cardWarn {
			t.Errorf("canceled shell card state = %v, want cardWarn", gm.lastToolCard)
		}
	})

	t.Run("queued !cmd runs after active agent run", func(t *testing.T) {
		m := NewModel(Options{})
		m.running = true
		ranShell := false
		m.shellRunFn = func(ctx context.Context, cwd, command string, exclude bool, ch chan tea.Msg) {
			ranShell = true
			ch <- shellDoneMsg{
				res:     agenttool.ShellCommandResult{Command: command, Output: "queued-ok\n", ExitCode: 0},
				exclude: exclude,
			}
		}
		m1 := typeInto(t, m, "!echo queued")
		queuedRes, _ := m1.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
		gm := queuedRes.(Model)
		if len(gm.queued) != 1 {
			t.Fatalf("queued len = %d, want 1", len(gm.queued))
		}
		ended, _ := gm.Update(runEndMsg{})
		gm = drainActiveRun(t, ended.(Model))
		if !ranShell {
			t.Fatal("expected queued !cmd to run after runEndMsg")
		}
	})

	t.Run("queued bare ! prints usage after active agent run", func(t *testing.T) {
		m := NewModel(Options{})
		m.running = true
		m1 := typeInto(t, m, "!")
		queuedRes, _ := m1.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
		gm := queuedRes.(Model)
		if len(gm.queued) != 1 {
			t.Fatalf("queued len = %d, want 1", len(gm.queued))
		}
		ended, _ := gm.Update(runEndMsg{})
		gm = ended.(Model)
		joined := strings.Join(blockTexts(gm.transcript), "\n")
		if !strings.Contains(joined, cli.ShellCommandUsage) {
			t.Errorf("expected usage message in transcript after queued bare !, got %q", joined)
		}
	})

	t.Run("Ctrl+C cancel restores queued input when quitArmed", func(t *testing.T) {
		m := NewModel(Options{})
		m.shellRunFn = func(ctx context.Context, cwd, command string, exclude bool, ch chan tea.Msg) {
			<-ctx.Done()
			ch <- shellDoneMsg{
				res:     agenttool.ShellCommandResult{Command: command, ExitCode: -1, Canceled: true, Err: ctx.Err()},
				exclude: exclude,
			}
		}
		m1 := typeInto(t, m, "!sleep 10")
		submitted, _ := m1.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
		queued := typeInto(t, submitted, "follow up prompt")
		queuedRes, _ := queued.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
		ctrlCRes, _ := queuedRes.Update(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl})
		gm := drainActiveRun(t, ctrlCRes.(Model))
		if len(gm.queued) != 0 {
			t.Errorf("queued should be drained into composer, got %d items", len(gm.queued))
		}
		if gm.input.Value() != "follow up prompt" {
			t.Errorf("restored composer = %q, want %q", gm.input.Value(), "follow up prompt")
		}
	})

	t.Run("remote !cmd is rejected", func(t *testing.T) {
		m := NewModel(Options{})
		got, _ := m.Update(remoteInputMsg{text: "!whoami"})
		joined := strings.Join(blockTexts(got.(Model).transcript), "\n")
		if !strings.Contains(joined, "disabled") {
			t.Errorf("expected remote rejection message, got %q", joined)
		}
	})

	t.Run("remote markdown image is not treated as ! shell command", func(t *testing.T) {
		m := NewModel(Options{})
		got, _ := m.Update(remoteInputMsg{text: "![alt](/tmp/nonexistent.png)"})
		joined := strings.Join(blockTexts(got.(Model).transcript), "\n")
		if strings.Contains(joined, "remote shell commands") {
			t.Errorf("markdown image should not trigger remote shell rejection: %q", joined)
		}
	})
}

func TestTUIShellLocalOnlyEscapeMatchesUpstream(t *testing.T) {
	store := newTestStore(t)
	s, history, err := newRunSessionWithStore(store, Options{Model: "test-model", ProviderName: "test"})
	if err != nil {
		t.Fatalf("newRunSessionWithStore: %v", err)
	}
	m := newModelWithSession(Options{Model: "test-model"}, s, history)
	m.width = 80
	m.height = 24
	m.shellRunFn = func(ctx context.Context, cwd, command string, exclude bool, ch chan tea.Msg) {
		ch <- shellChunkMsg{chunk: "secret-out\n"}
		ch <- shellDoneMsg{
			res:     agenttool.ShellCommandResult{Command: command, Output: "secret-out\n", ExitCode: 0},
			exclude: exclude,
		}
	}

	m1 := typeInto(t, m, "!!echo secret")
	submitted, _ := m1.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	gm := drainActiveRun(t, submitted.(Model))
	if len(s.agentCtx.Messages) != 0 {
		t.Fatalf("!! must not enter conversation context, got %d messages", len(s.agentCtx.Messages))
	}
	if _, msgs, err := store.Load(s.header.ID); err == nil && len(msgs) != 0 {
		t.Fatalf("!! must not persist shell output, got %d messages", len(msgs))
	}
	rendered := ""
	if gm.lastToolCard != nil {
		rendered = gm.lastToolCard.render(gm.theme, 80)
	}
	if !strings.Contains(rendered, "secret-out") || !strings.Contains(rendered, "(excluded from context)") {
		t.Fatalf("expected local output in shell card, got: %q", rendered)
	}
}

func TestTUIShellLocalModeStatusHint(t *testing.T) {
	m := NewModel(Options{})
	m.width = 80
	m.height = 24
	m2 := typeInto(t, m, "!!ls").(Model)
	if m2.input.shellMode != shellModeLocal || !strings.Contains(m2.effectiveStatusHint(), "local only") {
		t.Errorf("!! should show local-only shell mode hint, got %q", m2.effectiveStatusHint())
	}
}
