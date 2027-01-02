package goal

import (
	"context"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
	internalplan "github.com/sparrow-agent/sparrow-agent/internal/plan"
	"github.com/sparrow-agent/sparrow-agent/internal/runtime"
)

// CommandAction classifies the follow-up action a /plan or /goal command asks
// the hosting interactive client (TUI or REPL) to perform.
type CommandAction int

const (
	ActionNone CommandAction = iota
	ActionPrompt
	ActionApproveKeep
	ActionApproveFresh
	ActionApproveGoal
)

// CommandResult is the structured result returned by ExecuteCommand and the
// direct modal approval helpers.
type CommandResult struct {
	Notice       string
	Prompt       string
	Action       CommandAction
	PlanMessage  string
	ModeChanged  bool
	StateChanged bool
}

// Mode belongs to one interactive session. Only State is touched concurrently
// by the input watcher. Run-local fields are read after the stream has joined.
// Plan and Goal primitives delegate to internal/plan so CLI/TUI/REPL share
// the exact same semantics and persistence format as agent.Session.
type Mode struct {
	State *agenttool.GoalState
	Plan  bool

	draft                string
	approved             string
	draftStale           bool
	draftStructured      bool
	userOverrodeModel    bool
	userOverrodeThinking bool
	confirmStale         bool

	// Run-local fields populated during ConfigureWithPlanFallback and consumed in Finish.
	wasPlanRun       bool
	planDraftUpdated bool
	planRun          *planRunState
	restore          func()
	runningGoal      bool
}

type planRunState struct {
	mu            sync.Mutex
	drafted       bool
	updated       bool
	submittedTool bool
	submitEnabled bool
	lastStop      string
}

// UserOverrodeModel reports whether the user manually switched models in Plan mode.
func (m *Mode) UserOverrodeModel() bool { return m.userOverrodeModel }

// UserOverrodeThinking reports whether the user manually changed thinking level in Plan mode.
func (m *Mode) UserOverrodeThinking() bool { return m.userOverrodeThinking }

// ClearUserOverrides resets per-dimension manual override flags after exiting Plan mode.
func (m *Mode) ClearUserOverrides() {
	m.userOverrodeModel = false
	m.userOverrodeThinking = false
}

// Draft returns the currently retained plan draft text.
func (m *Mode) Draft() string { return m.draft }

// DraftStale reports whether the last plan revision ended abnormally while
// retaining an earlier draft.
func (m *Mode) DraftStale() bool { return m.draftStale }

// DraftStructured reports whether the current draft was submitted via submit_plan.
func (m *Mode) DraftStructured() bool { return m.draftStructured }

// LastRunDrafted reports whether the most recently finished Plan run produced
// or updated a draft.
func (m *Mode) LastRunDrafted() bool { return m.planDraftUpdated }

// WasPlanRun reports whether the most recently configured/finished run was a Plan run.
func (m *Mode) WasPlanRun() bool { return m.wasPlanRun }

// PersistedState returns the serializable Plan state matching agent.Session's format.
func (m *Mode) PersistedState() internalplan.PersistedState {
	mode := internalplan.ModeDefault
	if m.Plan {
		mode = internalplan.ModePlan
	}
	return internalplan.PersistedState{
		Mode:                 mode,
		Draft:                m.draft,
		DraftStale:           m.draftStale,
		DraftStructured:      m.draftStructured,
		UserOverrodeModel:    m.userOverrodeModel,
		UserOverrodeThinking: m.userOverrodeThinking,
	}
}

// RestorePersistedState restores Plan state loaded from a session branch.
func (m *Mode) RestorePersistedState(st internalplan.PersistedState) {
	m.Plan = internalplan.NormalizeMode(st.Mode) == internalplan.ModePlan
	m.draft = st.Draft
	m.draftStale = st.DraftStale
	m.draftStructured = st.DraftStructured
	m.userOverrodeModel = st.UserOverrodeModel
	m.userOverrodeThinking = st.UserOverrodeThinking
	m.confirmStale = false
	m.approved = ""
}

// MarkUserOverride records an explicit user /model or /think change while in
// Plan mode so exiting Plan mode preserves that dimension instead of reverting
// it to the pre-plan snapshot. Returns true if the persisted flags changed.
func (m *Mode) MarkUserOverride(modelChanged, thinkingChanged bool) bool {
	if !m.Plan || (!modelChanged && !thinkingChanged) {
		return false
	}
	nextModel := m.userOverrodeModel || modelChanged
	nextThink := m.userOverrodeThinking || thinkingChanged
	if nextModel == m.userOverrodeModel && nextThink == m.userOverrodeThinking {
		return false
	}
	m.userOverrodeModel = nextModel
	m.userOverrodeThinking = nextThink
	return true
}

func IsCommand(line string) bool {
	cmd, _, _ := strings.Cut(line, " ")
	return cmd == "/plan" || cmd == "/goal"
}

// Command returns a notice and an optional prompt. Keep generated plan text
// out of the prompt parser (file references, slash commands and shell escapes).
func (m *Mode) Command(line string) (string, string) {
	res := m.ExecuteCommand(line)
	return res.Notice, res.Prompt
}

// ExecuteCommand parses and applies a /plan or /goal command, returning a
// structured CommandResult so TUI and REPL can coordinate profile switching,
// persistence, and fresh-session handoffs without re-parsing text notices.
func (m *Mode) ExecuteCommand(line string) CommandResult {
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
			prev := m.Plan
			m.Plan = args == "on" || (args == "" && !m.Plan)
			changed := m.Plan != prev
			return CommandResult{
				Notice:       m.planStatusNotice(false),
				ModeChanged:  changed,
				StateChanged: changed,
			}
		case "status":
			return CommandResult{Notice: m.planStatusNotice(true)}
		case "proceed":
			return m.ApproveKeepContext(confirmedStale)
		case "proceed fresh", "fresh":
			return m.ApproveFreshSession("", confirmedStale)
		case "goal":
			return m.ApproveGoal(confirmedStale)
		default:
			prev := m.Plan
			m.Plan = true
			return CommandResult{
				Notice:       "plan mode on (read-only)",
				Prompt:       "Draft a plan for: " + args,
				Action:       ActionPrompt,
				ModeChanged:  !prev,
				StateChanged: !prev,
			}
		}
	}
	snap := m.State.Snapshot()
	switch args {
	case "", "status":
		var out strings.Builder
		printGoalStatus(&out, m.State)
		return CommandResult{Notice: strings.TrimSpace(out.String())}
	case "clear":
		m.State.Clear()
		return CommandResult{Notice: "goal cleared"}
	case "pause", "cancel":
		if snap.Status != agenttool.GoalPaused && snap.Status != agenttool.GoalBudgetLimited && snap.Status != agenttool.GoalActive {
			return CommandResult{Notice: "no active goal"}
		}
		if args == "cancel" {
			m.State.SetStatus(agenttool.GoalCanceled)
			return CommandResult{Notice: "goal canceled"}
		}
		m.State.SetStatus(agenttool.GoalPaused)
		return CommandResult{Notice: "goal paused"}
	}
	if m.Plan {
		return CommandResult{Notice: "read-only plan mode; use /plan goal or /plan off first"}
	}
	if args == "resume" {
		if snap.Status != agenttool.GoalPaused && snap.Status != agenttool.GoalBudgetLimited {
			return CommandResult{Notice: "no paused goal to resume"}
		}
		m.State.Resume()
		return CommandResult{
			Notice: "resuming goal",
			Prompt: "Continue working toward the goal.",
			Action: ActionPrompt,
		}
	}
	objective, budget, err := parseGoalObjective(args)
	if err != nil {
		return CommandResult{Notice: err.Error()}
	}
	if objective == "" {
		return CommandResult{Notice: "usage: /goal [--tokens N] <objective>"}
	}
	m.State.Start(newGoalID(), objective, budget)
	return CommandResult{
		Notice: "goal set",
		Prompt: "Work toward the goal.",
		Action: ActionPrompt,
	}
}

func (m *Mode) planStatusNotice(includeDraft bool) string {
	status := "plan mode off"
	if m.Plan {
		status = "plan mode on (read-only)"
	}
	if includeDraft && m.draft != "" {
		if m.draftStale {
			status += "\n(previous draft from an earlier successful revision; last revision did not finish)"
		}
		status += "\n" + m.draft
	}
	return status
}

// CanApprove checks whether a draft exists and is ready for approval without
// mutating Plan mode, draftStale, or Goal state (except arming confirmStale
// when warning once about an unfinished revision).
func (m *Mode) CanApprove(cmdHint string, allowStale bool) (string, bool) {
	confirmed := m.confirmStale || allowStale
	m.confirmStale = false
	if strings.TrimSpace(m.draft) == "" {
		return "no draft available; use /plan <task> first", false
	}
	if m.draftStale && !confirmed {
		m.confirmStale = true
		return "last plan revision did not finish (interrupted, error or truncated); draft is still the previous version - review with /plan status, or run " + cmdHint + " again to confirm executing this version", false
	}
	return "", true
}

func (m *Mode) checkApprovalReady(cmdHint string, allowStale bool) (string, bool) {
	if strings.TrimSpace(m.draft) == "" {
		return "no draft available; use /plan <task> first", false
	}
	if m.draftStale && !allowStale {
		m.confirmStale = true
		return "last plan revision did not finish (interrupted, error or truncated); draft is still the previous version - review with /plan status, or run " + cmdHint + " again to confirm executing this version", false
	}
	m.draftStale = false
	m.confirmStale = false
	return "", true
}

// ApproveKeepContext exits Plan mode and prepares execution in the current
// session context.
func (m *Mode) ApproveKeepContext(allowStale bool) CommandResult {
	if msg, ok := m.checkApprovalReady("/plan proceed", allowStale); !ok {
		return CommandResult{Notice: msg}
	}
	prev := m.Plan
	m.Plan = false
	planMsg := internalplan.FormatApprovedPlanMessage(m.draft, "")
	m.approved = planMsg
	return CommandResult{
		Notice:       "plan approved",
		Prompt:       "Execute the approved plan.",
		Action:       ActionApproveKeep,
		PlanMessage:  planMsg,
		ModeChanged:  prev,
		StateChanged: true,
	}
}

// ApproveFreshSession exits Plan mode and prepares execution in a brand-new
// session linked to oldSessionID.
func (m *Mode) ApproveFreshSession(oldSessionID string, allowStale bool) CommandResult {
	if msg, ok := m.checkApprovalReady("/plan proceed fresh", allowStale); !ok {
		return CommandResult{Notice: msg}
	}
	prev := m.Plan
	m.Plan = false
	m.approved = ""
	planMsg := internalplan.FormatApprovedPlanMessage(m.draft, oldSessionID)
	return CommandResult{
		Notice:       "plan approved for fresh session",
		Prompt:       "Execute the approved plan above.",
		Action:       ActionApproveFresh,
		PlanMessage:  planMsg,
		ModeChanged:  prev,
		StateChanged: true,
	}
}

// ApproveGoal exits Plan mode and starts an autonomous Goal executing the draft.
func (m *Mode) ApproveGoal(allowStale bool) CommandResult {
	if m.State == nil {
		m.State = agenttool.NewGoalState()
	}
	if msg, ok := m.checkApprovalReady("/plan goal", allowStale); !ok {
		return CommandResult{Notice: msg}
	}
	prev := m.Plan
	m.Plan = false
	m.approved = ""
	m.State.Start(newGoalID(), "Execute this approved plan:\n"+m.draft, 0)
	return CommandResult{
		Notice:       "plan approved as goal",
		Prompt:       "Work toward the approved goal.",
		Action:       ActionApproveGoal,
		ModeChanged:  prev,
		StateChanged: true,
	}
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
	m.wasPlanRun = m.Plan
	m.planDraftUpdated = false
	m.runningGoal = m.State != nil && m.State.Snapshot().Status == agenttool.GoalActive && !m.Plan
	instruction := m.approved
	if m.Plan || m.runningGoal {
		original := ac.Tools
		m.restore = func() { ac.Tools = original }
		var reg *agenttool.ToolRegistry
		var baseList []agentcore.AgentTool
		if cfg.Batch.Registry != nil {
			baseList = cfg.Batch.Registry.List()
		}
		if m.Plan {
			var filtered []agentcore.AgentTool
			filtered, reg = internalplan.FilterReadOnlyTools(baseList, planFallback)
			pr := &planRunState{submitEnabled: len(filtered) > 0}
			m.planRun = pr
			m.confirmStale = false
			prevDraft := m.draft
			prevDraftStale := m.draftStale
			prevDraftStructured := m.draftStructured
			if pr.submitEnabled {
				submitTool := &internalplan.SubmitPlanTool{
					OnSubmit: func(_, planText, _ string) error {
						pr.mu.Lock()
						pr.submittedTool = true
						pr.drafted = true
						pr.updated = true
						m.draft = planText
						m.draftStale = false
						m.draftStructured = true
						pr.mu.Unlock()
						return nil
					},
				}
				_ = reg.Register(submitTool)
			}
			instruction = internalplan.ReadOnlyInstructionForTools(filtered)
			cfg.GetFollowUpMessages = nil
			cfg.Reminders = cfg.Reminders.WithoutToolReminders()
			prevStop := cfg.ShouldStopAfterTurn
			cfg.ShouldStopAfterTurn = func(ctx context.Context, ac *agentcore.AgentContext) bool {
				pr.mu.Lock()
				submitted := pr.submittedTool
				pr.mu.Unlock()
				return submitted || (prevStop != nil && prevStop(ctx, ac))
			}
			cfg.OnTurnEnd = func(turn agentcore.TurnEndEvent) {
				pr.mu.Lock()
				pr.lastStop = turn.Message.StopReason
				submitted := pr.submittedTool
				keepStructured := pr.submitEnabled && prevDraftStructured && prevDraft != ""
				pr.mu.Unlock()
				if submitted || keepStructured {
					return
				}
				if draft, ok := internalplan.ExtractTurnDraft(turn); ok {
					pr.mu.Lock()
					changed := draft != prevDraft || prevDraftStale || prevDraftStructured
					m.draft = draft
					m.draftStale = false
					m.draftStructured = false
					pr.drafted = true
					if changed {
						pr.updated = true
					}
					pr.mu.Unlock()
				}
			}
		} else {
			reg = agenttool.NewToolRegistry()
			for _, t := range baseList {
				if t.Name() != "goal_complete" && t.Name() != "goal_blocked" {
					_ = reg.Register(t)
				}
			}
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
		tokens, _ := internalplan.GoalTurnActivity([]agentcore.AgentMessage{turn.Message})
		evidence = internalplan.VerificationOutput(turn.ToolResults)
		state.RecordIteration(tokens, len(turn.ToolResults) > 0 && !internalplan.OnlyErrors(turn.ToolResults))
		if cont, status := internalplan.GoalFollowUpDecision(state.Snapshot()); !cont && status != agenttool.GoalIdle {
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
		return []agentcore.AgentMessage{message(internalplan.GoalContinuationPrompt)}
	}
	return internalplan.GoalSystemInstruction(state.Snapshot().Objective)
}

func (m *Mode) Finish() string {
	if m.restore != nil {
		m.restore()
		m.restore = nil
	}
	m.approved = ""
	m.confirmStale = false
	if m.Plan && m.draft != "" {
		var (
			drafted       bool
			lastStop      string
			submitEnabled bool
			updated       bool
		)
		if pr := m.planRun; pr != nil {
			pr.mu.Lock()
			drafted = pr.drafted
			lastStop = pr.lastStop
			submitEnabled = pr.submitEnabled
			updated = pr.updated
			pr.mu.Unlock()
		}
		m.planDraftUpdated = updated
		m.planRun = nil
		structured := m.draftStructured

		abnormal := lastStop == "" ||
			lastStop == agentcore.StopReasonAborted ||
			lastStop == agentcore.StopReasonError ||
			lastStop == agentcore.StopReasonLength
		keepExistingStructured := submitEnabled && structured && !abnormal
		if !drafted && !keepExistingStructured {
			m.draftStale = true
			return "plan revision unfinished; previous draft retained - review with /plan status; /plan proceed or /plan goal will ask to confirm the previous version"
		}
		if updated {
			return "draft updated; run /plan proceed (current context), /plan proceed fresh (new session), or /plan goal"
		}
		return "draft retained; run /plan proceed (current context), /plan proceed fresh (new session), or /plan goal"
	}
	m.planRun = nil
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
