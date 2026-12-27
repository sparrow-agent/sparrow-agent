package tui

import (
	tea "charm.land/bubbletea/v2"
	"context"
	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
	"testing"
)

func TestPlanShortcutAndGoalCancel(t *testing.T) {
	m := NewModel(Options{})
	m.session = &runSession{}
	m.input.SetValue("unsent")
	key := tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModShift}
	next, _ := m.Update(key)
	m = next.(Model)
	if !m.session.work.Plan || m.input.Value() != "unsent" {
		t.Fatal("toggle lost draft")
	}
	m.execSlash("/plan off", false)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	m.session.cancelRun = cancel
	m.startRunFn = func(string) (chan tea.Msg, tea.Cmd) { return make(chan tea.Msg), nil }
	next, _ = m.execSlash("/goal test", true)
	m = next.(Model)
	if !m.running {
		t.Fatal("goal did not start")
	}
	m.Update(key)
	if m.session.work.Plan {
		t.Fatal("toggle while busy")
	}
	m.input.SetValue("/goal cancel")
	m.enqueueFromComposer()
	if ctx.Err() == nil || m.session.work.State.Snapshot().Status != agenttool.GoalCanceled {
		t.Fatal("did not cancel")
	}
}
