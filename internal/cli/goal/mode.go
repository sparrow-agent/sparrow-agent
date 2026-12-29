package goal

import (
	"context"
	"strings"
	"unicode/utf8"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
	"github.com/sparrow-agent/sparrow-agent/internal/runtime"
)

// Mode belongs to one interactive session. Only State is touched concurrently
// by the input watcher. Run-local fields are read after the stream has joined.
type Mode struct {
	State           *agenttool.GoalState
	Plan            bool
	draft, approved string
	draftStale      bool
	confirmStale    bool
	planRunDrafted  bool
	restore         func()
	runningGoal     bool
}

func IsCommand(line string) bool {
	cmd, _, _ := strings.Cut(line, " ")
	return cmd == "/plan" || cmd == "/goal"
}

// Command returns a notice and an optional prompt. Keep generated plan text
// out of the prompt parser (file references, slash commands and shell escapes).
func (m *Mode) Command(line string) (string, string) {
	if m.State == nil {
		m.State = agenttool.NewGoalState()
	}
	cmd, args, _ := strings.Cut(line, " ")
	args = strings.TrimSpace(args)
	confirmedStale := m.confirmStale
	m.confirmStale = false
	if cmd == "/plan" {
		switch args {
		case "on", "off", "":
			m.Plan = args == "on" || (args == "" && !m.Plan)
		case "status":
		case "proceed", "goal":
			if m.draft == "" {
				return "no draft available; use /plan <task> first", ""
			}
			if m.draftStale {
				if !confirmedStale {
					m.confirmStale = true
					return "last plan revision did not finish (interrupted, error or truncated); draft is still the previous version - review with /plan status, or run /plan " + args + " again to confirm executing this version", ""
				}
				m.draftStale = false
			}
			m.Plan = false
			if args == "proceed" {
				m.approved = m.draft
				return "plan approved", "Execute the approved plan."
			}
			m.State.Start(newGoalID(), "Execute this approved plan:\n"+m.draft, 0)
			return "plan approved as goal", "Work toward the approved goal."
		default:
			m.Plan = true
			m.draft = ""
			m.draftStale = false
			return "plan mode on (read-only)", "Draft a plan for: " + args
		}
		status := "plan mode off"
		if m.Plan {
			status = "plan mode on (read-only)"
		}
		if args == "status" && m.draft != "" {
			if m.draftStale {
				status += "\n(previous draft from an earlier successful revision; last revision did not finish)"
			}
			status += "\n" + m.draft
		}
		return status, ""
	}
	snap := m.State.Snapshot()
	switch args {
	case "", "status":
		var out strings.Builder
		printGoalStatus(&out, m.State)
		return strings.TrimSpace(out.String()), ""
	case "clear":
		m.State.Clear()
		return "goal cleared", ""
	case "pause", "cancel":
		if snap.Status != agenttool.GoalPaused && snap.Status != agenttool.GoalBudgetLimited && snap.Status != agenttool.GoalActive {
			return "no active goal", ""
		}
		if args == "cancel" {
			m.State.SetStatus(agenttool.GoalCanceled)
			return "goal canceled", ""
		}
		m.State.SetStatus(agenttool.GoalPaused)
		return "goal paused", ""
	}
	if m.Plan {
		return "read-only plan mode; use /plan goal or /plan off first", ""
	}
	if args == "resume" {
		if snap.Status != agenttool.GoalPaused && snap.Status != agenttool.GoalBudgetLimited {
			return "no paused goal to resume", ""
		}
		m.State.Resume()
		return "resuming goal", "Continue working toward the goal."
	}
	objective, budget, err := parseGoalObjective(args)
	if err != nil {
		return err.Error(), ""
	}
	if objective == "" {
		return "usage: /goal [--tokens N] <objective>", ""
	}
	m.State.Start(newGoalID(), objective, budget)
	return "goal set", "Work toward the goal."
}

// Interrupt handles local control input without waiting for a queued turn.
func (m *Mode) Interrupt(line string) bool {
	if m.State == nil || (line != "/goal pause" && line != "/goal cancel") {
		return false
	}
	status := agenttool.GoalPaused
	if line == "/goal cancel" {
		status = agenttool.GoalCanceled
	}
	return m.State.StopActive(status)
}

func message(text string) agentcore.UserMessage {
	return agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent(text)}}
}

func (m *Mode) Configure(cfg *runtime.RunConfig, ac *agentcore.AgentContext) {
	m.ConfigureWithPlanFallback(cfg, ac, nil)
}

func (m *Mode) ConfigureWithPlanFallback(cfg *runtime.RunConfig, ac *agentcore.AgentContext, planFallback func() []agentcore.AgentTool) {
	m.runningGoal = m.State != nil && m.State.Snapshot().Status == agenttool.GoalActive && !m.Plan
	instruction := m.approved
	if m.Plan || m.runningGoal {
		original := ac.Tools
		m.restore = func() { ac.Tools = original }
		reg := agenttool.NewToolRegistry()
		base := cfg.Batch.Registry
		if base != nil {
			for _, t := range base.List() {
				if m.Plan {
					// Fail closed for plugins, delegation, scheduling and future edit tools.
					switch t.(type) {
					case *agenttool.ReadTool, *agenttool.GrepTool, *agenttool.FindTool, *agenttool.LsTool:
					default:
						// Explicit read-only semantic marker (repo_map, symbol_inspect,
						// blast_radius); semantic_edit and future tools stay excluded.
						ro, ok := t.(interface{ ReadOnlySemantic() bool })
						if !ok || !ro.ReadOnlySemantic() {
							continue
						}
					}
				}
				if t.Name() != "goal_complete" && t.Name() != "goal_blocked" {
					_ = reg.Register(t)
				}
			}
		}
		if m.Plan && base != nil && len(base.List()) > 0 && len(reg.List()) == 0 && planFallback != nil {
			for _, t := range planFallback() {
				_ = reg.Register(t)
			}
		}
		if m.Plan {
			m.planRunDrafted = false
			m.confirmStale = false
			instruction = "Read-only planning. Use only the available read-only inspection tools. Return a self-contained proposed plan for user approval. Do not implement it."
			cfg.GetFollowUpMessages = nil
			cfg.Reminders = cfg.Reminders.WithoutToolReminders()
			cfg.OnTurnEnd = func(turn agentcore.TurnEndEvent) {
				a := turn.Message
				if len(a.ToolCalls()) == 0 && a.StopReason != agentcore.StopReasonAborted && a.StopReason != agentcore.StopReasonError && a.StopReason != agentcore.StopReasonLength {
					if draft := strings.TrimSpace(agentcore.ContentToText(a.Content)); draft != "" {
						m.draft = draft
						m.draftStale = false
						m.planRunDrafted = true
					}
				}
			}
		} else {
			instruction = m.configureGoal(cfg, ac, reg)
		}
		ac.Tools = reg.List()
		cfg.Batch.Registry = reg
	}
	if instruction != "" {
		prev := cfg.TransformContext
		cfg.TransformContext = func(ctx context.Context, msgs agentcore.MessageList) agentcore.MessageList {
			if prev != nil {
				msgs = prev(ctx, msgs)
			}
			return append(msgs, message(runtime.WrapSystemReminder(instruction)))
		}
	}
}

func (m *Mode) configureGoal(cfg *runtime.RunConfig, ac *agentcore.AgentContext, reg *agenttool.ToolRegistry) string {
	state := m.State
	var evidence []string
	verify := func(quote string) bool {
		if utf8.RuneCountInString(quote) < 4 || len(ac.Messages) == 0 {
			return false
		}
		current, ok := ac.Messages[len(ac.Messages)-1].(agentcore.AssistantMessage)
		if !ok || len(current.ToolCalls()) != 1 {
			return false
		}
		for _, result := range evidence {
			if strings.Contains(result, quote) {
				return true
			}
		}
		return false
	}
	_ = reg.Register(&agenttool.GoalCompleteTool{State: state, Verify: verify})
	_ = reg.Register(&agenttool.GoalBlockedTool{State: state})
	cfg.OnTurnEnd = func(turn agentcore.TurnEndEvent) {
		tokens, _ := goalTurnActivity([]agentcore.AgentMessage{turn.Message})
		evidence = verificationOutput(turn.ToolResults)
		state.RecordIteration(tokens, len(turn.ToolResults) > 0 && !onlyErrors(turn.ToolResults))
		if cont, status := goalFollowUpDecision(state.Snapshot()); !cont && status != agenttool.GoalIdle {
			state.StopActive(status)
		}
	}
	stop := cfg.ShouldStopAfterTurn
	cfg.ShouldStopAfterTurn = func(ctx context.Context, ac *agentcore.AgentContext) bool {
		return state.Snapshot().Status != agenttool.GoalActive || (stop != nil && stop(ctx, ac))
	}
	follow := cfg.GetFollowUpMessages
	cfg.GetFollowUpMessages = func(ctx context.Context, ac *agentcore.AgentContext) []agentcore.AgentMessage {
		if ctx.Err() != nil || state.Snapshot().Status != agenttool.GoalActive {
			return nil
		}
		if follow != nil {
			if due := follow(ctx, ac); len(due) > 0 {
				return due
			}
		}
		return []agentcore.AgentMessage{message(goalContinuationPrompt)}
	}
	return "Objective: " + state.Snapshot().Objective + "\n" + goalContinuationPrompt + " Verify via an available read, find, grep, ls or bash tool. Quote at least four characters from the preceding successful verification output in evidence."
}

// Reject mixed batches. A write or failed check in the same turn could
// have invalidated every other result, even when calls ran concurrently.
func verificationOutput(results []agentcore.ToolResultMessage) []string {
	var output []string
	for _, r := range results {
		if r.IsError {
			return nil
		}
		switch r.ToolName {
		case "read", "find", "grep", "ls", "bash":
			output = append(output, agentcore.ContentToText(r.Content))
		default:
			return nil
		}
	}
	return output
}

func onlyErrors(results []agentcore.ToolResultMessage) bool {
	for _, r := range results {
		if !r.IsError {
			return false
		}
	}
	return true
}

func (m *Mode) Finish() string {
	if m.restore != nil {
		m.restore()
		m.restore = nil
	}
	m.approved = ""
	m.confirmStale = false
	if m.Plan && m.draft != "" {
		if !m.planRunDrafted {
			m.draftStale = true
			return "plan revision unfinished; previous draft retained - review with /plan status; /plan proceed or /plan goal will ask to confirm the previous version"
		}
		return "draft retained; /plan status, /plan proceed or /plan goal"
	}
	if m.State == nil {
		return ""
	}
	paused := m.State.StopActive(agenttool.GoalPaused)
	if !m.runningGoal && !paused {
		return ""
	}
	m.runningGoal = false
	snap := m.State.Snapshot()
	if snap.Status == agenttool.GoalCanceled {
		return "goal canceled"
	}
	var out strings.Builder
	printGoalOutcome(&out, snap)
	return strings.TrimSpace(out.String())
}
