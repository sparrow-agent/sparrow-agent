// Package goal shares planning and bounded goal execution between interactive clients.
package goal

import (
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/ui"
	internalplan "github.com/sparrow-agent/sparrow-agent/internal/plan"
)

const (
	goalMaxAutomaticTurns = internalplan.GoalMaxAutomaticTurns
	goalMaxNoProgress     = internalplan.GoalMaxNoProgress
)

// newGoalID delegates to the shared plan/goal engine.
func newGoalID() string { return internalplan.NewGoalID() }

// parseGoalObjective splits an optional leading "--tokens N" flag from the
// objective text. N accepts a bare integer or a k/m suffix (100k, 1m). The flag
// must lead; anything after it (or the whole string when absent) is the
// objective.
func parseGoalObjective(args string) (objective string, budget int, err error) {
	rest := args
	if strings.HasPrefix(rest, "--tokens") {
		rest = strings.TrimSpace(strings.TrimPrefix(rest, "--tokens"))
		var valTok string
		if i := strings.IndexAny(rest, " \t"); i >= 0 {
			valTok = rest[:i]
			rest = strings.TrimSpace(rest[i+1:])
		} else {
			valTok = rest
			rest = ""
		}
		budget, err = parseTokenBudget(valTok)
		if err != nil {
			return "", 0, err
		}
	}
	return rest, budget, nil
}

// parseTokenBudget parses a token count with an optional k/m (×1000/×1000000)
// suffix, case-insensitive. It rejects a non-positive or malformed value.
func parseTokenBudget(s string) (int, error) {
	s = strings.TrimSpace(strings.ToLower(s))
	if s == "" {
		return 0, fmt.Errorf("--tokens requires a value (e.g. --tokens 100k)")
	}
	mult := 1
	switch {
	case strings.HasSuffix(s, "k"):
		mult = 1000
		s = strings.TrimSuffix(s, "k")
	case strings.HasSuffix(s, "m"):
		mult = 1000000
		s = strings.TrimSuffix(s, "m")
	}
	n, convErr := strconv.Atoi(s)
	if convErr != nil || n <= 0 || n > math.MaxInt/mult {
		return 0, fmt.Errorf("invalid --tokens value %q (want a positive number, optionally with k/m)", s)
	}
	return n * mult, nil
}

// goalFollowUpDecision delegates to the shared plan/goal engine.
func goalFollowUpDecision(snap agenttool.GoalSnapshot) (cont bool, terminal agenttool.GoalStatus) {
	return internalplan.GoalFollowUpDecision(snap)
}

// goalTurnActivity delegates to the shared plan/goal engine.
func goalTurnActivity(tail []agentcore.AgentMessage) (outputTokens int, hadTool bool) {
	return internalplan.GoalTurnActivity(tail)
}

// printGoalOutcome prints a one-line result banner after a goal run settles,
// keyed on the terminal status the run reached.
func printGoalOutcome(out io.Writer, snap agenttool.GoalSnapshot) {
	color := ui.Enabled()
	switch snap.Status {
	case agenttool.GoalComplete:
		fmt.Fprintf(out, "%s goal complete: %s\n", ui.Colorize(color, ui.Green, "✓"), snap.Summary)
	case agenttool.GoalBlocked:
		fmt.Fprintf(out, "%s goal blocked: %s\n", ui.Colorize(color, ui.Red, "⚠"), snap.BlockReason)
	case agenttool.GoalBudgetLimited:
		fmt.Fprintf(out, "%s goal paused — token budget reached (%d / %d). Run /goal resume to continue.\n",
			ui.Colorize(color, ui.Yellow, "⏸"), snap.TokensUsed, snap.TokenBudget)
	case agenttool.GoalPaused:
		fmt.Fprintf(out, "%s goal paused after %d turns. Run /goal resume to continue, or /goal clear to drop it.\n",
			ui.Colorize(color, ui.Yellow, "⏸"), snap.Iterations)
	}
}

// printGoalStatus prints a summary of the current goal state for a bare /goal.
func printGoalStatus(out io.Writer, goal *agenttool.GoalState) {
	snap := goal.Snapshot()
	if snap.Status == agenttool.GoalIdle {
		fmt.Fprintln(out, "no goal set — run /goal <objective> to start one")
		return
	}
	fmt.Fprintf(out, "goal:       %s\n", snap.Objective)
	fmt.Fprintf(out, "status:     %s\n", snap.Status)
	fmt.Fprintf(out, "iterations: %d\n", snap.Iterations)
	if snap.TokenBudget > 0 {
		fmt.Fprintf(out, "tokens:     %d / %d\n", snap.TokensUsed, snap.TokenBudget)
	} else {
		fmt.Fprintf(out, "tokens:     %d (no budget)\n", snap.TokensUsed)
	}
	if !snap.StartedAt.IsZero() {
		fmt.Fprintf(out, "elapsed:    %s\n", time.Since(snap.StartedAt).Round(time.Second))
	}
	if snap.Summary != "" {
		fmt.Fprintf(out, "summary:    %s\n", snap.Summary)
	}
	if snap.BlockReason != "" {
		fmt.Fprintf(out, "blocked:    %s\n", snap.BlockReason)
	}
}
