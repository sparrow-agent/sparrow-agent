package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/sparrow-agent/sparrow-agent/internal/review"
)

func execTeaCmd(cmd tea.Cmd) []tea.Msg {
	if cmd == nil {
		return nil
	}
	msg := cmd()
	if batch, ok := msg.(tea.BatchMsg); ok {
		var out []tea.Msg
		for _, sub := range batch {
			out = append(out, execTeaCmd(sub)...)
		}
		return out
	}
	return []tea.Msg{msg}
}

func TestTUIVerifySlashRunsLocally(t *testing.T) {
	m, s := newBtwTestModel(t, "unexpected")
	s.cwd = t.TempDir()
	s.acceptEngine = review.NewAcceptanceEngine(review.GateConfig{Cwd: s.cwd, ManualOnly: true})

	next, cmd := m.runSlash("/verify --last")
	m2 := next.(Model)
	if !m2.running || m2.verifyCancel == nil || cmd == nil {
		t.Fatalf("expected /verify to start background verification, running=%v", m2.running)
	}
	found := false
	for _, batchMsg := range execTeaCmd(cmd) {
		if done, ok := batchMsg.(verifyDoneMsg); ok {
			found = true
			if !strings.Contains(string(done), "No verification report") {
				t.Fatalf("unexpected /verify result: %s", done)
			}
			next3, _ := m2.update(done)
			m3 := next3.(Model)
			if m3.running || m3.verifyCancel != nil {
				t.Fatalf("expected idle after verifyDoneMsg, running=%v", m3.running)
			}
		}
	}
	if !found {
		t.Fatal("batch did not produce verifyDoneMsg")
	}
}

func TestTUIVerifyRequiresIdleSession(t *testing.T) {
	m, _ := newBtwTestModel(t, "unexpected")
	m.running = true
	next, cmd := m.runSlash("/verify")
	m2 := next.(Model)
	if !m2.running || m2.verifyCancel != nil || cmd != nil {
		t.Fatal("running session must not start /verify")
	}
}
