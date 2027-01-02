package plan

import (
	"strconv"
	"time"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
)

// GoalMaxAutomaticTurns caps how many autonomous continuations a single goal
// run will issue before pausing.
const GoalMaxAutomaticTurns = 25

// GoalMaxNoProgress pauses the run after this many consecutive tool-free turns.
const GoalMaxNoProgress = 3

// GoalContinuationPrompt is the follow-up injected each autonomous turn to keep
// the model working toward the active goal.
const GoalContinuationPrompt = "Continue working toward the goal. When every requirement is " +
	"verifiably met, call goal_complete alone with a summary and evidence. If you hit a true impasse you cannot work " +
	"around, call goal_blocked with concrete evidence. Otherwise keep going — do not stop or ask " +
	"the user whether to continue."

// NewGoalID returns a short unique identifier for a goal run.
func NewGoalID() string { return "goal-" + strconv.FormatInt(time.Now().UnixNano(), 36) }

// GoalFollowUpDecision decides from a goal snapshot whether the autonomous loop
// should issue another continuation turn. When cont is false and terminal is
// GoalIdle, the goal is already in a terminal state.
func GoalFollowUpDecision(snap agenttool.GoalSnapshot) (cont bool, terminal agenttool.GoalStatus) {
	if snap.Status != agenttool.GoalActive {
		return false, agenttool.GoalIdle
	}
	if snap.TokenBudget > 0 && snap.TokensUsed >= snap.TokenBudget {
		return false, agenttool.GoalBudgetLimited
	}
	if snap.Iterations >= GoalMaxAutomaticTurns {
		return false, agenttool.GoalPaused
	}
	if snap.NoProgress >= GoalMaxNoProgress {
		return false, agenttool.GoalPaused
	}
	return true, agenttool.GoalIdle
}

// GoalTurnActivity sums output tokens across assistant messages in tail and
// reports whether any tool activity occurred.
func GoalTurnActivity(tail []agentcore.AgentMessage) (outputTokens int, hadTool bool) {
	for _, m := range tail {
		switch msg := m.(type) {
		case agentcore.AssistantMessage:
			if msg.Usage != nil {
				outputTokens += msg.Usage.OutputTokens
			}
			if len(msg.ToolCalls()) > 0 {
				hadTool = true
			}
		case agentcore.ToolResultMessage:
			hadTool = true
		}
	}
	return outputTokens, hadTool
}

// VerificationOutput extracts text outputs from a pure, error-free batch of
// verification tool results. Mixed batches (including writes) or failed tool
// calls invalidate the batch so stale evidence cannot be cited.
func VerificationOutput(results []agentcore.ToolResultMessage) []string {
	var output []string
	for _, r := range results {
		if r.IsError {
			return nil
		}
		switch r.ToolName {
		case "read", "find", "grep", "ls", "bash", "git_inspect":
			output = append(output, agentcore.ContentToText(r.Content))
		default:
			return nil
		}
	}
	return output
}

// OnlyErrors reports whether every tool result in results errored.
func OnlyErrors(results []agentcore.ToolResultMessage) bool {
	for _, r := range results {
		if !r.IsError {
			return false
		}
	}
	return true
}

// GoalSystemInstruction builds the ephemeral system-reminder text injected on
// active goal turns.
func GoalSystemInstruction(objective string) string {
	return "Objective: " + objective + "\n" + GoalContinuationPrompt +
		" Verify via an available read, find, grep, ls, bash or git_inspect tool. " +
		"Quote at least four characters from the preceding successful verification output in evidence."
}
