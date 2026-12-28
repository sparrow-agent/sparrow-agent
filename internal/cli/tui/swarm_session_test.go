package tui

import (
	"context"
	"testing"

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
	if out := m.renderContent(); len(out) == 0 {
		t.Fatal("expected swarm board rendered before inline content")
	}
	m.resetTranscriptForSession()
	if m.swarmBoard.active {
		t.Fatal("session transcript reset must close open swarm board modal")
	}
}
