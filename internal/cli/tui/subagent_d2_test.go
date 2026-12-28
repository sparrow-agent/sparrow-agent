package tui

import (
	"strings"
	"testing"
	"time"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
)

func TestSubagentPanelModelAndDone(t *testing.T) {
	var p subagentPanel
	now := time.Now()
	p.updateWithModel("id1", "inspect", "gpt-x", "Reading", 10, now)
	out := p.view(Theme{}, 120, now)
	if !strings.Contains(out, "gpt-x") || !strings.Contains(out, "Reading") {
		t.Fatalf("panel row missing model: %q", out)
	}
	p.add("callA:worker1", "w1", now)
	p.add("callA:worker2", "w2", now)
	if !p.removePrefix("callA:") || len(p.order) != 1 || p.order[0] != "id1" {
		t.Fatalf("removePrefix failed: order=%v", p.order)
	}

	m := Model{subagents: p}
	next, _ := m.Update(subagentProgressMsg{id: "id1", desc: "inspect", model: "gpt-x", activity: "Done", done: true})
	m2 := next.(Model)
	if got := m2.subagents.active(); got != 0 {
		t.Fatalf("Done progress did not remove panel row, active=%d", got)
	}
}

func TestBridgeProgressCarriesModelAndDone(t *testing.T) {
	ch := newEventChan()
	h := newStreamHandler(ch, nil)
	h.OnEvent(agentcore.SubAgentProgressEvent{ToolCallID: "t1", Model: "m2", Activity: "Done", Done: true})
	msgs := drain(ch)
	if len(msgs) != 1 {
		t.Fatalf("msgs = %d", len(msgs))
	}
	m := msgs[0].(subagentProgressMsg)
	if m.model != "m2" || !m.done || m.activity != "Done" {
		t.Fatalf("bridge progress msg = %+v", m)
	}
}
