package tui

import (
	"context"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/swarm"
)

func TestSwarmSessionRebindResetsWorkersAndClosesModal(t *testing.T) {
	mgr := newTestSwarmManagerForTUI(t)
	waitFalse := false
	// Spawn a worker that finishes quickly or blocks; rebind must cancel/wait & clear roster.
	if _, err := mgr.Add(context.Background(), "c1", swarm.AddRequest{
		Name: "bgw", Brief: "work", Model: "fast", Wait: &waitFalse,
	}); err != nil {
		t.Fatalf("Add: %v", err)
	}
	s := &runSession{swarmMgr: mgr, cwd: t.TempDir()}
	s.rebindSessionHooks("clear")
	if len(mgr.Status()) != 0 || len(mgr.Board(0)) != 0 {
		t.Fatalf("session rebind should Reset swarm roster and board, got %+v", mgr.Status())
	}
	defer s.subagentTracker.Close()

	m := NewModel(Options{
		Model:        "claude-opus-4-8",
		ProviderName: "anthropic",
		Tools:        []agentcore.AgentTool{mgr.Tool()},
	})
	m.width = 80
	m.height = 24
	m.swarmBoard = newSwarmBoard(mgr, 1)
	m.inlineMode = true
	if !m.inlineModalActive() {
		t.Fatal("swarmBoard modal must be reported by inlineModalActive in inline mode")
	}
	view := m.View()
	if !view.AltScreen || len(view.Content) == 0 {
		t.Fatalf("inline View() with swarmBoard open must use AltScreen full modal, got %+v", view)
	}
	// Drive open and close through m.Update (wrapInlineUpdate path) to verify
	// inline mode switches cleanly to modal and back without stale ticks.
	next, _ := m.Update(swarmBoardTickMsg{seq: m.swarmBoard.seq})
	m = next.(Model)
	closed, _ := m.handleSwarmBoardKey(tea.KeyPressMsg{Code: tea.KeyEscape})
	m = closed.(Model)
	if m.swarmBoard.active {
		t.Fatal("Esc should close board modal")
	}
	if v := m.View(); v.AltScreen {
		t.Fatal("inline View() must return to AltScreen=false after closing swarmBoard modal")
	}
	m.swarmBoard = newSwarmBoard(mgr, m.swarmBoard.seq+1)
	m.resetTranscriptForSession()
	if m.swarmBoard.active {
		t.Fatal("session transcript reset must close open swarm board modal")
	}
}
