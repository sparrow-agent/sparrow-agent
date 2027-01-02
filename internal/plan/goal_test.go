package plan

import (
	"testing"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
)

func TestGoalFollowUpDecision(t *testing.T) {
	cases := []struct {
		name     string
		snap     agenttool.GoalSnapshot
		wantCont bool
		wantTerm agenttool.GoalStatus
	}{
		{
			name:     "inactive leaves status",
			snap:     agenttool.GoalSnapshot{Status: agenttool.GoalComplete},
			wantCont: false,
			wantTerm: agenttool.GoalIdle,
		},
		{
			name:     "active under limits continues",
			snap:     agenttool.GoalSnapshot{Status: agenttool.GoalActive, Iterations: 1, NoProgress: 0, TokenBudget: 100, TokensUsed: 50},
			wantCont: true,
			wantTerm: agenttool.GoalIdle,
		},
		{
			name:     "budget exhausted",
			snap:     agenttool.GoalSnapshot{Status: agenttool.GoalActive, TokenBudget: 100, TokensUsed: 100},
			wantCont: false,
			wantTerm: agenttool.GoalBudgetLimited,
		},
		{
			name:     "iteration cap hit",
			snap:     agenttool.GoalSnapshot{Status: agenttool.GoalActive, Iterations: GoalMaxAutomaticTurns},
			wantCont: false,
			wantTerm: agenttool.GoalPaused,
		},
		{
			name:     "no progress cap hit",
			snap:     agenttool.GoalSnapshot{Status: agenttool.GoalActive, NoProgress: GoalMaxNoProgress},
			wantCont: false,
			wantTerm: agenttool.GoalPaused,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cont, term := GoalFollowUpDecision(tc.snap)
			if cont != tc.wantCont || term != tc.wantTerm {
				t.Fatalf("got (%v, %q), want (%v, %q)", cont, term, tc.wantCont, tc.wantTerm)
			}
		})
	}
}

func TestVerificationOutput(t *testing.T) {
	res := func(name, text string, isErr bool) agentcore.ToolResultMessage {
		return agentcore.ToolResultMessage{
			ToolName: name,
			Content:  agentcore.ContentList{agentcore.NewTextContent(text)},
			IsError:  isErr,
		}
	}

	if got := VerificationOutput([]agentcore.ToolResultMessage{
		res("read", "alpha", false),
		res("git_inspect", "status ok", false),
		res("bash", "PASS", false),
	}); len(got) != 3 {
		t.Fatalf("expected 3 verification outputs including git_inspect, got %v", got)
	}

	if got := VerificationOutput([]agentcore.ToolResultMessage{
		res("read", "alpha", false),
		res("write", "done", false),
	}); len(got) != 0 {
		t.Fatalf("mixed write batch must invalidate evidence, got %v", got)
	}

	if got := VerificationOutput([]agentcore.ToolResultMessage{
		res("bash", "fail", true),
		res("read", "alpha", false),
	}); len(got) != 0 {
		t.Fatalf("errored call in batch must invalidate evidence, got %v", got)
	}
}
