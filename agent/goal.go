package agent

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
	internalplan "github.com/sparrow-agent/sparrow-agent/internal/plan"
)

// GoalStatus identifies the lifecycle state of a session's autonomous goal.
type GoalStatus string

const (
	GoalIdle          GoalStatus = ""
	GoalActive        GoalStatus = "active"
	GoalPaused        GoalStatus = "paused"
	GoalCanceled      GoalStatus = "canceled"
	GoalBlocked       GoalStatus = "blocked"
	GoalComplete      GoalStatus = "complete"
	GoalBudgetLimited GoalStatus = "budget_limited"
)

// GoalState is an immutable, SDK-owned snapshot of the session's autonomous
// goal state.
type GoalState struct {
	ID          string     `json:"id,omitempty"`
	Objective   string     `json:"objective,omitempty"`
	Summary     string     `json:"summary,omitempty"`
	BlockReason string     `json:"blockReason,omitempty"`
	Status      GoalStatus `json:"status,omitempty"`
	Iterations  int        `json:"iterations,omitempty"`
	NoProgress  int        `json:"noProgress,omitempty"`
	TokenBudget int        `json:"tokenBudget,omitempty"`
	TokensUsed  int        `json:"tokensUsed,omitempty"`
	StartedAt   time.Time  `json:"startedAt,omitzero"`
}

func goalStateFromSnapshot(snap agenttool.GoalSnapshot) GoalState {
	return GoalState{
		ID:          snap.ID,
		Objective:   snap.Objective,
		Summary:     snap.Summary,
		BlockReason: snap.BlockReason,
		Status:      GoalStatus(snap.Status),
		Iterations:  snap.Iterations,
		NoProgress:  snap.NoProgress,
		TokenBudget: snap.TokenBudget,
		TokensUsed:  snap.TokensUsed,
		StartedAt:   snap.StartedAt,
	}
}

// GoalState returns a concurrency-safe snapshot of the session's autonomous
// goal state.
func (s *Session) GoalState() GoalState {
	if s.goalState == nil {
		return GoalState{}
	}
	return goalStateFromSnapshot(s.goalState.Snapshot())
}

// StartGoal activates an autonomous goal loop with an optional token budget
// (0 means unlimited). Must be called while idle and outside [ModePlan].
func (s *Session) StartGoal(ctx context.Context, objective string, tokenBudget int) error {
	trimmed := strings.TrimSpace(objective)
	if trimmed == "" {
		return errors.New("agent: StartGoal requires a non-empty objective")
	}
	if tokenBudget < 0 {
		return errors.New("agent: StartGoal token budget must be non-negative")
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	release, err := s.acquireIdleOp()
	if err != nil {
		return err
	}
	defer release()

	if s.isPlanMode() {
		return errors.New("agent: cannot start a goal while in plan mode")
	}
	if s.goalState == nil {
		s.goalState = agenttool.NewGoalState()
	}
	s.goalState.Start(internalplan.NewGoalID(), trimmed, tokenBudget)
	s.emitEvent(GoalStateChangedEvent{State: s.GoalState()})
	return nil
}

// PauseGoal pauses an active autonomous goal. Safe to call while a run is
// active; returns true if the goal transitioned from active to paused.
func (s *Session) PauseGoal() bool {
	if s.goalState == nil || !s.goalState.StopActive(agenttool.GoalPaused) {
		return false
	}
	s.emitEvent(GoalStateChangedEvent{State: s.GoalState()})
	return true
}

// CancelGoal cancels an active autonomous goal. Safe to call while a run is
// active; returns true if the goal transitioned from active to canceled.
func (s *Session) CancelGoal() bool {
	if s.goalState == nil || !s.goalState.StopActive(agenttool.GoalCanceled) {
		return false
	}
	s.emitEvent(GoalStateChangedEvent{State: s.GoalState()})
	return true
}

// ResumeGoal reactivates a paused or budget-limited goal while idle and outside
// [ModePlan].
func (s *Session) ResumeGoal(ctx context.Context) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	release, err := s.acquireIdleOp()
	if err != nil {
		return err
	}
	defer release()

	if s.isPlanMode() {
		return errors.New("agent: cannot resume a goal while in plan mode")
	}
	if s.goalState == nil {
		return errors.New("agent: no paused goal to resume")
	}
	st := s.goalState.Snapshot().Status
	if st != agenttool.GoalPaused && st != agenttool.GoalBudgetLimited {
		return errors.New("agent: no paused goal to resume")
	}
	s.goalState.Resume()
	s.emitEvent(GoalStateChangedEvent{State: s.GoalState()})
	return nil
}

// ClearGoal resets the session's goal state to [GoalIdle] while idle.
func (s *Session) ClearGoal() error {
	release, err := s.acquireIdleOp()
	if err != nil {
		return err
	}
	defer release()

	if s.goalState == nil {
		return nil
	}
	wasIdle := s.goalState.Snapshot().Status == agenttool.GoalIdle
	s.goalState.Clear()
	if !wasIdle {
		s.emitEvent(GoalStateChangedEvent{State: s.GoalState()})
	}
	return nil
}
