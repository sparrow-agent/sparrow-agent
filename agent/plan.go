package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
	internalplan "github.com/sparrow-agent/sparrow-agent/internal/plan"
	"github.com/sparrow-agent/sparrow-agent/internal/runtime"
	"github.com/sparrow-agent/sparrow-agent/session"
)

// CollaborationMode selects whether the session runs in normal coding mode or
// read-only planning mode.
type CollaborationMode string

const (
	// ModeDefault is normal execution mode using the session's configured tools.
	ModeDefault CollaborationMode = "default"
	// ModePlan restricts each run to read-only inspection tools via a per-run
	// override layer without modifying persistent tool boundaries.
	ModePlan CollaborationMode = "plan"
)

// PlanState is a concurrency-safe snapshot of the session's Plan mode state.
type PlanState struct {
	Mode       CollaborationMode `json:"mode"`
	Draft      string            `json:"draft,omitempty"`
	DraftStale bool              `json:"draftStale,omitempty"`
	Running    bool              `json:"running,omitempty"`
}

type planModeConfig struct {
	mode            CollaborationMode
	modeSet         bool
	profileOverride ModelProfile
}

// PlanOption configures [WithPlan] and [Session.SetCollaborationMode].
type PlanOption func(*planModeConfig)

// WithInitialMode sets the starting collaboration mode for [WithPlan].
func WithInitialMode(mode CollaborationMode) PlanOption {
	return func(c *planModeConfig) {
		c.mode = mode
		c.modeSet = true
	}
}

func validateCollaborationMode(mode CollaborationMode) error {
	switch mode {
	case ModeDefault, ModePlan:
		return nil
	default:
		return fmt.Errorf("agent: invalid collaboration mode %q", mode)
	}
}

func normalizeCollaborationMode(mode CollaborationMode) CollaborationMode {
	if mode == "" {
		return ModeDefault
	}
	return mode
}

// PlanState returns an immutable snapshot of the session's current Plan mode
// state. Safe to call concurrently at any time with no side effects.
func (s *Session) PlanState() PlanState {
	s.planMu.RLock()
	defer s.planMu.RUnlock()
	return PlanState{
		Mode:       normalizeCollaborationMode(s.planMode),
		Draft:      s.planDraft,
		DraftStale: s.planDraftStale,
		Running:    s.planRunning,
	}
}

func (s *Session) isPlanMode() bool {
	s.planMu.RLock()
	defer s.planMu.RUnlock()
	return s.planMode == ModePlan
}

func (s *Session) currentBatchRegistry() *agenttool.ToolRegistry {
	if reg := s.activeBatchReg.Load(); reg != nil {
		return reg
	}
	return s.runCfg.Batch.Registry
}

// SetCollaborationMode switches the session between [ModeDefault] and
// [ModePlan] while idle. It never modifies persistent tool sets or writes
// sparrow.tool_set entries; when bound to a session.Store it appends a
// sparrow.plan_state custom entry only when the mode changes. Returns
// [ErrSessionBusy] while a run is active or [ErrSessionClosed] after Close.
func (s *Session) SetCollaborationMode(ctx context.Context, mode CollaborationMode, opts ...PlanOption) error {
	if err := validateCollaborationMode(mode); err != nil {
		return err
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	var modeCfg planModeConfig
	for _, o := range opts {
		if o != nil {
			o(&modeCfg)
		}
	}

	release, err := s.acquireIdleOp()
	if err != nil {
		return err
	}
	defer release()

	s.persistMu.Lock()
	s.planMu.RLock()
	oldMode := normalizeCollaborationMode(s.planMode)
	draft := s.planDraft
	draftStale := s.planDraftStale
	draftStructured := s.planDraftStructured
	s.planMu.RUnlock()

	if oldMode == mode {
		s.persistMu.Unlock()
		return nil
	}

	var (
		modelChanged bool
		modelEv      ModelConfigChangedEvent
	)
	if mode == ModePlan {
		effectiveProfile := mergeModelProfile(s.planProfiles.PlanProfile, modeCfg.profileOverride)
		profPlan, pErr := s.prepareRuntimeProfileLocked(effectiveProfile.Model, effectiveProfile.ThinkingLevel)
		if pErr != nil {
			s.persistMu.Unlock()
			return pErr
		}
		snap := s.capturePrePlanSnapshotLocked()
		if s.store != nil {
			if pErr := s.persistPlanStateLocked(internalplan.PersistedState{
				Mode:            internalplan.ModePlan,
				Draft:           draft,
				DraftStale:      draftStale,
				DraftStructured: draftStructured,
			}); pErr != nil {
				s.persistMu.Unlock()
				return pErr
			}
		}
		s.prePlanSnap = snap
		s.planMu.Lock()
		s.planMode = ModePlan
		s.userOverrodeModelInPlan = false
		s.userOverrodeThinkingInPlan = false
		s.planMu.Unlock()
		modelChanged, modelEv = s.applyRuntimeProfileLocked(profPlan)
		modelEv.Reason = "plan_enter"
	} else {
		_, restoreModel, _, restoreThinking := s.resolvePlanExitProfileDecisionLocked(ModelProfile{})
		if s.store != nil {
			if pErr := s.persistPlanStateLocked(internalplan.PersistedState{
				Mode:            internalplan.ModeDefault,
				Draft:           draft,
				DraftStale:      draftStale,
				DraftStructured: draftStructured,
			}); pErr != nil {
				s.persistMu.Unlock()
				return pErr
			}
		}
		modelChanged, modelEv = s.restorePrePlanSnapshotLocked(restoreModel, restoreThinking)
		modelEv.Reason = "plan_exit"
		s.prePlanSnap = prePlanSnapshot{}
		s.planMu.Lock()
		s.planMode = ModeDefault
		s.userOverrodeModelInPlan = false
		s.userOverrodeThinkingInPlan = false
		s.planMu.Unlock()
	}
	s.persistMu.Unlock()

	s.emitEvent(CollaborationModeChangedEvent{
		Old: oldMode,
		New: mode,
	})
	if modelChanged {
		s.emitEvent(modelEv)
	}
	return nil
}

// RequestPlan atomically ensures the session is in [ModePlan] and starts a
// planning or revision prompt without releasing control between the mode
// transition and run acquisition (preventing concurrent callers from switching
// back to [ModeDefault] before the run starts). Existing drafts are retained so
// an interrupted or failed revision marks the previous draft stale.
func (s *Session) RequestPlan(ctx context.Context, taskOrRevision string) (string, error) {
	trimmed := strings.TrimSpace(taskOrRevision)
	if trimmed == "" {
		return "", errors.New("agent: RequestPlan requires a non-empty task or revision")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}

	release, err := s.acquireIdleOp()
	if err != nil {
		return "", err
	}
	released := false
	defer func() {
		if !released {
			release()
		}
	}()

	s.persistMu.Lock()
	s.planMu.RLock()
	oldMode := normalizeCollaborationMode(s.planMode)
	draft := s.planDraft
	draftStale := s.planDraftStale
	draftStructured := s.planDraftStructured
	s.planMu.RUnlock()

	var (
		modelChanged bool
		modelEv      ModelConfigChangedEvent
	)
	if oldMode != ModePlan {
		effectiveProfile := s.planProfiles.PlanProfile
		profPlan, pErr := s.prepareRuntimeProfileLocked(effectiveProfile.Model, effectiveProfile.ThinkingLevel)
		if pErr != nil {
			s.persistMu.Unlock()
			return "", pErr
		}
		snap := s.capturePrePlanSnapshotLocked()
		if s.store != nil {
			if pErr := s.persistPlanStateLocked(internalplan.PersistedState{
				Mode:            internalplan.ModePlan,
				Draft:           draft,
				DraftStale:      draftStale,
				DraftStructured: draftStructured,
			}); pErr != nil {
				s.persistMu.Unlock()
				return "", pErr
			}
		}
		s.prePlanSnap = snap
		s.planMu.Lock()
		s.planMode = ModePlan
		s.userOverrodeModelInPlan = false
		s.userOverrodeThinkingInPlan = false
		s.planMu.Unlock()
		modelChanged, modelEv = s.applyRuntimeProfileLocked(profPlan)
		modelEv.Reason = "plan_enter"
	}
	hasDraft := draft != ""
	s.persistMu.Unlock()

	if oldMode != ModePlan {
		s.emitEvent(CollaborationModeChangedEvent{
			Old: oldMode,
			New: ModePlan,
		})
		if modelChanged {
			s.emitEvent(modelEv)
		}
	}

	// Atomically hand off from opBusy to stateRunning under stateMu so no
	// concurrent SetCollaborationMode/Prompt/Reset can slip in between.
	s.stateMu.Lock()
	if s.state == stateClosed || s.closing {
		s.opBusy = false
		s.idleOps.Done()
		released = true
		s.stateMu.Unlock()
		return "", ErrSessionClosed
	}
	s.opBusy = false
	s.idleOps.Done()
	released = true
	runCtx, runCancel := context.WithCancel(ctx)
	idleCh := make(chan struct{})
	s.state = stateRunning
	s.queueOpen = true
	s.runCancel = runCancel
	s.idleCh = idleCh
	s.steerQueue = nil
	s.followUpQueue = nil
	s.stateMu.Unlock()

	prompt := "Draft a plan for: " + trimmed
	if hasDraft {
		prompt = "Revise the plan based on: " + trimmed
	}
	content := agentcore.ContentList{agentcore.NewTextContent(prompt)}
	return s.runContentAcquired(ctx, runCtx, runCancel, content, runtime.StreamHandler{}, nil, false)
}

func (s *Session) persistPlanStateLocked(st internalplan.PersistedState) error {
	if s.store == nil {
		return nil
	}
	payload, err := internalplan.EncodeState(st)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	entry := session.Entry{
		ID:        session.NewEntryID(),
		ParentID:  s.leafID,
		Timestamp: now,
		Type:      session.EntryTypeCustom,
		Custom: &session.CustomData{
			CustomType: session.PlanStateCustomType,
			Data:       payload,
		},
	}
	toAppend := []session.Entry{entry}
	if seed, ok := s.rootToolSetEntryLocked(now); ok {
		entry.ParentID = seed.ID
		toAppend = []session.Entry{seed, entry}
	}
	appended, err := s.store.Append(s.id, toAppend...)
	if err != nil {
		return err
	}
	s.pendingRootTools = false
	s.leafID = appended[len(appended)-1].ID
	return nil
}

// PlanApprovalTarget selects how an approved plan transitions into execution.
type PlanApprovalTarget string

const (
	// ApprovalKeepContext exits Plan mode in the current session, persists the
	// approved plan as a UserMessage, and executes in the existing history.
	ApprovalKeepContext PlanApprovalTarget = "keep_context"
	// ApprovalFreshSession creates a new sibling session linked via
	// Header.ParentSession containing only the approved plan message, keeping
	// the planning session intact for later inspection/resume.
	ApprovalFreshSession PlanApprovalTarget = "fresh_session"
	// ApprovalGoal exits Plan mode, persists the approved plan, and activates
	// an autonomous goal loop with verification-gated completion tools.
	ApprovalGoal PlanApprovalTarget = "goal"
)

var (
	// ErrNoPlanDraft is returned by [Session.ApprovePlan] when no plan draft exists.
	ErrNoPlanDraft = errors.New("agent: no plan draft available")
	// ErrStaleDraft is returned by [Session.ApprovePlan] when the last revision
	// did not finish and [ApprovePlanOptions.AllowStaleDraft] is false.
	ErrStaleDraft = errors.New("agent: plan draft is stale (last revision unfinished)")
)

// ModelProfile specifies optional model and thinking-level overrides for a
// collaboration phase.
type ModelProfile struct {
	Model         string `json:"model,omitempty"`
	ThinkingLevel string `json:"thinking_level,omitempty"`
}

// ApprovePlanOptions configures [Session.ApprovePlan].
type ApprovePlanOptions struct {
	Target          PlanApprovalTarget
	AllowStaleDraft bool
	ExecProfile     *ModelProfile
	GoalTokenBudget int
}

// PlanSessionFactory creates a fresh sibling session for [ApprovalFreshSession].
type PlanSessionFactory func(ctx context.Context, parent *Session) (*Session, error)

// PlanHandoff describes the prepared execution session returned by
// [Session.ApprovePlan]. ApprovePlan does not block executing the plan; call
// [PlanHandoff.Run] to start streaming implementation.
type PlanHandoff struct {
	Session      *Session
	OldSessionID string
	Target       PlanApprovalTarget
	Prompt       string

	pendingPlanLeafID   string
	pendingPlanMsgCount int
}

// Run streams execution of the approved plan on h.Session. When h.Session's
// latest message is still the unexecuted approved-plan UserMessage persisted by
// ApprovePlan, Run executes it directly without appending a duplicate user turn.
func (h *PlanHandoff) Run(ctx context.Context, onEvent func(Event)) (string, error) {
	if h == nil || h.Session == nil {
		return "", errors.New("agent: PlanHandoff has no target session")
	}
	h.Session.persistMu.Lock()
	canReuseTail := h.pendingPlanMsgCount > 0 &&
		len(h.Session.agentCtx.Messages) == h.pendingPlanMsgCount &&
		h.Session.leafID == h.pendingPlanLeafID
	if canReuseTail {
		h.pendingPlanMsgCount = 0
		h.pendingPlanLeafID = ""
	}
	h.Session.persistMu.Unlock()
	if canReuseTail {
		return h.Session.runExistingTail(ctx, onEvent)
	}
	return h.Session.StreamEvents(ctx, h.Prompt, onEvent)
}

func validatePlanApprovalTarget(target PlanApprovalTarget) (PlanApprovalTarget, error) {
	if target == "" {
		return ApprovalKeepContext, nil
	}
	switch target {
	case ApprovalKeepContext, ApprovalFreshSession, ApprovalGoal:
		return target, nil
	default:
		return "", fmt.Errorf("agent: invalid plan approval target %q", target)
	}
}

// ApprovePlan exits Plan mode and prepares execution for the current draft
// without blocking to run the implementation loop. It returns [ErrNoPlanDraft]
// if no draft exists, or [ErrStaleDraft] if the draft is stale and
// AllowStaleDraft is false (leaving Plan mode and DraftStale unchanged).
func (s *Session) ApprovePlan(ctx context.Context, opts ApprovePlanOptions) (*PlanHandoff, error) {
	target, err := validatePlanApprovalTarget(opts.Target)
	if err != nil {
		return nil, err
	}
	if opts.GoalTokenBudget < 0 {
		return nil, errors.New("agent: goal token budget must be non-negative")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	release, err := s.acquireIdleOp()
	if err != nil {
		return nil, err
	}
	defer release()

	s.persistMu.Lock()
	s.planMu.RLock()
	oldMode := normalizeCollaborationMode(s.planMode)
	draft := s.planDraft
	draftStale := s.planDraftStale
	draftStructured := s.planDraftStructured
	s.planMu.RUnlock()
	s.persistMu.Unlock()

	if strings.TrimSpace(draft) == "" {
		return nil, ErrNoPlanDraft
	}
	if draftStale && !opts.AllowStaleDraft {
		return nil, ErrStaleDraft
	}

	effectiveExec := s.planProfiles.ExecProfile
	if opts.ExecProfile != nil {
		effectiveExec = mergeModelProfile(effectiveExec, *opts.ExecProfile)
	}

	switch target {
	case ApprovalFreshSession:
		var fresh *Session
		if s.planSessionFactory != nil {
			fresh, err = s.planSessionFactory(ctx, s)
			if err != nil {
				return nil, fmt.Errorf("agent: create fresh plan session: %w", err)
			}
			if fresh == nil {
				return nil, errors.New("agent: plan session factory returned nil session")
			}
			s.persistMu.Lock()
			targetModel, restoreModel, targetThinking, restoreThinking := s.resolvePlanExitProfileDecisionLocked(effectiveExec)
			snap := s.prePlanSnap
			s.persistMu.Unlock()

			fresh.persistMu.Lock()
			var pErr error
			if targetModel != "" || targetThinking != "" {
				var profPlan *runtimeProfilePlan
				profPlan, pErr = fresh.prepareRuntimeProfileLocked(targetModel, targetThinking)
				if pErr == nil {
					if snap.valid && (restoreModel || restoreThinking) {
						fresh.prePlanSnap = snap
						fresh.restorePrePlanSnapshotLocked(restoreModel, restoreThinking)
						fresh.prePlanSnap = prePlanSnapshot{}
					}
					fresh.applyRuntimeProfileLocked(profPlan)
				}
			} else if snap.valid && (restoreModel || restoreThinking) {
				fresh.prePlanSnap = snap
				fresh.restorePrePlanSnapshotLocked(restoreModel, restoreThinking)
				fresh.prePlanSnap = prePlanSnapshot{}
			}
			fresh.persistMu.Unlock()
			if pErr != nil {
				_ = fresh.Close()
				return nil, pErr
			}
		} else {
			childCfg, activeTools := s.freshSessionConfigLocked(&effectiveExec)
			fresh, err = newWithConfig(childCfg)
			if err != nil {
				return nil, fmt.Errorf("agent: create fresh plan session: %w", err)
			}
			if err := fresh.narrowActiveToolsTo(activeTools); err != nil {
				_ = fresh.Close()
				return nil, fmt.Errorf("agent: sync fresh plan session tools: %w", err)
			}
		}
		planMsg := internalplan.FormatApprovedPlanMessage(draft, s.id)
		leafID, msgCount, err := fresh.appendAndPersistUserMessage(planMsg)
		if err != nil {
			_ = fresh.Close()
			return nil, err
		}

		// Exit Plan mode on the parent only after the fresh session is fully ready.
		delta, modelChanged, modelEv, pErr := s.exitPlanAfterApproval(draft, draftStructured)
		if pErr != nil {
			_ = fresh.Close()
			return nil, pErr
		}
		s.emitPlanStateDelta(delta)
		if modelChanged {
			s.emitEvent(modelEv)
		}
		return &PlanHandoff{
			Session:             fresh,
			OldSessionID:        s.id,
			Target:              ApprovalFreshSession,
			Prompt:              "Execute the approved plan above.",
			pendingPlanLeafID:   leafID,
			pendingPlanMsgCount: msgCount,
		}, nil

	case ApprovalGoal:
		planMsg := internalplan.FormatApprovedPlanMessage(draft, "")
		s.persistMu.Lock()
		targetModel, restoreModel, targetThinking, restoreThinking := s.resolvePlanExitProfileDecisionLocked(effectiveExec)
		profPlan, pErr := s.prepareRuntimeProfileLocked(targetModel, targetThinking)
		if pErr != nil {
			s.persistMu.Unlock()
			return nil, pErr
		}
		if s.store != nil {
			if pErr := s.persistPlanStateLocked(internalplan.PersistedState{
				Mode:            internalplan.ModeDefault,
				Draft:           draft,
				DraftStale:      false,
				DraftStructured: draftStructured,
			}); pErr != nil {
				s.persistMu.Unlock()
				return nil, pErr
			}
		}
		leafID, msgCount, mErr := s.appendAndPersistUserMessageLocked(planMsg)
		if mErr != nil {
			if s.store != nil {
				resyncDelta := s.resyncFromLeafLocked()
				s.persistMu.Unlock()
				s.emitPlanStateDelta(resyncDelta)
				return nil, mErr
			}
			s.persistMu.Unlock()
			return nil, mErr
		}
		restoredChanged, restoredEv := s.restorePrePlanSnapshotLocked(restoreModel, restoreThinking)
		appliedChanged, appliedEv := s.applyRuntimeProfileLocked(profPlan)
		modelChanged := restoredChanged || appliedChanged
		modelEv := restoredEv
		if appliedChanged {
			modelEv = appliedEv
		}
		modelEv.Reason = "plan_approve"
		s.prePlanSnap = prePlanSnapshot{}
		delta := s.restorePlanStateLocked(internalplan.PersistedState{
			Mode:            internalplan.ModeDefault,
			Draft:           draft,
			DraftStale:      false,
			DraftStructured: draftStructured,
		})
		s.persistMu.Unlock()

		if s.goalState == nil {
			s.goalState = agenttool.NewGoalState()
		}
		s.goalState.Start(internalplan.NewGoalID(), "Execute this approved plan:\n"+draft, opts.GoalTokenBudget)
		s.emitPlanStateDelta(delta)
		if modelChanged {
			s.emitEvent(modelEv)
		}
		s.emitEvent(GoalStateChangedEvent{State: s.GoalState()})
		return &PlanHandoff{
			Session:             s,
			OldSessionID:        s.id,
			Target:              ApprovalGoal,
			Prompt:              "Work toward the approved goal.",
			pendingPlanLeafID:   leafID,
			pendingPlanMsgCount: msgCount,
		}, nil

	default: // ApprovalKeepContext
		planMsg := internalplan.FormatApprovedPlanMessage(draft, "")
		s.persistMu.Lock()
		targetModel, restoreModel, targetThinking, restoreThinking := s.resolvePlanExitProfileDecisionLocked(effectiveExec)
		profPlan, pErr := s.prepareRuntimeProfileLocked(targetModel, targetThinking)
		if pErr != nil {
			s.persistMu.Unlock()
			return nil, pErr
		}
		if s.store != nil {
			if pErr := s.persistPlanStateLocked(internalplan.PersistedState{
				Mode:            internalplan.ModeDefault,
				Draft:           draft,
				DraftStale:      false,
				DraftStructured: draftStructured,
			}); pErr != nil {
				s.persistMu.Unlock()
				return nil, pErr
			}
		}
		leafID, msgCount, mErr := s.appendAndPersistUserMessageLocked(planMsg)
		if mErr != nil {
			if s.store != nil {
				resyncDelta := s.resyncFromLeafLocked()
				s.persistMu.Unlock()
				s.emitPlanStateDelta(resyncDelta)
				return nil, mErr
			}
			s.persistMu.Unlock()
			return nil, mErr
		}
		restoredChanged, restoredEv := s.restorePrePlanSnapshotLocked(restoreModel, restoreThinking)
		appliedChanged, appliedEv := s.applyRuntimeProfileLocked(profPlan)
		modelChanged := restoredChanged || appliedChanged
		modelEv := restoredEv
		if appliedChanged {
			modelEv = appliedEv
		}
		modelEv.Reason = "plan_approve"
		s.prePlanSnap = prePlanSnapshot{}
		delta := s.restorePlanStateLocked(internalplan.PersistedState{
			Mode:            internalplan.ModeDefault,
			Draft:           draft,
			DraftStale:      false,
			DraftStructured: draftStructured,
		})
		s.persistMu.Unlock()

		if oldMode != ModeDefault || delta.draftChanged {
			s.emitPlanStateDelta(delta)
		}
		if modelChanged {
			s.emitEvent(modelEv)
		}
		return &PlanHandoff{
			Session:             s,
			OldSessionID:        s.id,
			Target:              ApprovalKeepContext,
			Prompt:              "Execute the approved plan above.",
			pendingPlanLeafID:   leafID,
			pendingPlanMsgCount: msgCount,
		}, nil
	}
}

func (s *Session) exitPlanAfterApproval(draft string, draftStructured bool) (planStateDelta, bool, ModelConfigChangedEvent, error) {
	s.persistMu.Lock()
	defer s.persistMu.Unlock()
	_, restoreModel, _, restoreThinking := s.resolvePlanExitProfileDecisionLocked(ModelProfile{})
	if s.store != nil {
		if pErr := s.persistPlanStateLocked(internalplan.PersistedState{
			Mode:            internalplan.ModeDefault,
			Draft:           draft,
			DraftStale:      false,
			DraftStructured: draftStructured,
		}); pErr != nil {
			return planStateDelta{}, false, ModelConfigChangedEvent{}, pErr
		}
	}
	modelChanged, modelEv := s.restorePrePlanSnapshotLocked(restoreModel, restoreThinking)
	modelEv.Reason = "plan_exit"
	s.prePlanSnap = prePlanSnapshot{}
	delta := s.restorePlanStateLocked(internalplan.PersistedState{
		Mode:            internalplan.ModeDefault,
		Draft:           draft,
		DraftStale:      false,
		DraftStructured: draftStructured,
	})
	return delta, modelChanged, modelEv, nil
}

func (s *Session) narrowActiveToolsTo(allowed []string) error {
	want := make(map[string]bool, len(allowed))
	for _, n := range allowed {
		want[strings.ToLower(strings.TrimSpace(n))] = true
	}
	s.persistMu.Lock()
	var narrowed []agentcore.AgentTool
	changed := false
	for _, t := range s.env.Tools {
		if want[strings.ToLower(strings.TrimSpace(t.Name()))] {
			narrowed = append(narrowed, t)
		} else {
			changed = true
		}
	}
	if !changed {
		s.persistMu.Unlock()
		return nil
	}
	s.applyActiveToolsLocked(narrowed)
	names := s.toolNamesLocked()
	store := s.store
	id := s.id
	s.persistMu.Unlock()

	if store != nil && id != "" {
		return store.UpdateHeader(id, func(h *session.Header) error {
			h.ActiveTools = names
			h.HasActiveTools = true
			return nil
		})
	}
	return nil
}

func (s *Session) freshSessionConfigLocked(execProfile *ModelProfile) (sessionConfig, []string) {
	s.persistMu.Lock()
	childCfg := cloneSessionConfig(s.initCfg)
	if s.store != nil && childCfg.sessionStore == nil {
		childCfg.sessionStore = s.store
	}
	activeTools := s.toolNamesLocked()
	activeSet := make(map[string]bool, len(activeTools))
	for _, n := range activeTools {
		activeSet[strings.ToLower(strings.TrimSpace(n))] = true
	}
	customSet := make(map[string]bool, len(childCfg.customTools)+len(s.extToolNames))
	filteredCustom := make([]Tool, 0, len(childCfg.customTools))
	for _, ct := range childCfg.customTools {
		key := strings.ToLower(strings.TrimSpace(ct.Name))
		customSet[key] = true
		if activeSet[key] {
			filteredCustom = append(filteredCustom, ct)
		}
	}
	for name := range s.extToolNames {
		customSet[name] = true
	}
	childCfg.customTools = filteredCustom

	activeBuiltins := make([]string, 0, len(activeTools))
	for _, n := range activeTools {
		if !customSet[strings.ToLower(strings.TrimSpace(n))] {
			activeBuiltins = append(activeBuiltins, n)
		}
	}
	// Preserve the parent session's effective active tool boundary (including
	// tools narrowed via Resume or runtime SetTools) so fresh sessions never
	// fail-open to the default full toolset.
	childCfg.toolProfile = ""
	childCfg.toolProfileSet = false
	if len(activeBuiltins) == 0 {
		childCfg.noTools = true
		childCfg.allowedTools = nil
	} else {
		childCfg.noTools = false
		childCfg.allowedTools = activeBuiltins
	}

	var effExec ModelProfile
	if execProfile != nil {
		effExec = *execProfile
	}
	targetModel, restoreModel, targetThinking, restoreThinking := s.resolvePlanExitProfileDecisionLocked(effExec)

	childCfg.parentSessionID = s.id
	curModel := s.model
	if restoreModel && s.prePlanSnap.valid {
		snap := s.prePlanSnap
		childCfg.model = snap.model
		childCfg.modelSet = snap.model != ""
		if snap.providerExplicit {
			childCfg.provider = snap.providerName
			childCfg.providerSet = snap.providerName != ""
		} else {
			childCfg.provider = ""
			childCfg.providerSet = false
		}
		childCfg.baseURL = snap.baseURL
		childCfg.baseURLSet = snap.baseURL != ""
		childCfg.protocol = snap.protocol
		childCfg.protocolSet = snap.protocol != ""
		if childCfg.appCfg != nil {
			childCfg.appCfg.Provider = ""
			childCfg.appCfg.BaseURL = ""
			childCfg.appCfg.Protocol = ""
			childCfg.appCfg.APIKey = ""
		}
		switch {
		case s.creds != nil && snap.providerName != "" && s.creds.OverrideKey(snap.providerName) != "":
			childCfg.apiKey = s.creds.OverrideKey(snap.providerName)
		case snap.providerName != "" &&
			snap.providerName == s.baseProvName &&
			snap.baseURL == s.baseEndpointURL &&
			snap.protocol == s.baseEndpointProto &&
			s.apiKey != "":
			childCfg.apiKey = s.apiKey
		default:
			childCfg.apiKey = ""
		}
		if childCfg.modelEntry != nil {
			entryID := strings.TrimSpace(childCfg.modelEntry.ID)
			if entryID != "" && entryID != snap.model && entryID != snap.modelAlias {
				childCfg.modelEntry = nil
			}
		}
		curModel = snap.model
	} else {
		childCfg.model = s.model
		childCfg.modelSet = s.model != ""
		if s.providerExplicit {
			childCfg.provider = s.env.ProviderName
			childCfg.providerSet = s.env.ProviderName != ""
		} else {
			childCfg.provider = ""
			childCfg.providerSet = false
		}
		childCfg.baseURL = s.baseURL
		childCfg.baseURLSet = s.baseURL != ""
		childCfg.protocol = s.protocol
		childCfg.protocolSet = s.protocol != ""
		// Always clear constructor-time appCfg routing/credential defaults so
		// applyConfigDefaults never re-injects stale provider/baseURL/apiKey after
		// runtime SetModel or SwitchLeaf.
		if childCfg.appCfg != nil {
			childCfg.appCfg.Provider = ""
			childCfg.appCfg.BaseURL = ""
			childCfg.appCfg.Protocol = ""
			childCfg.appCfg.APIKey = ""
		}
		// Carry an explicit credential override strictly for the active provider
		// (including keys supplied via SetModel + WithModelAPIKey). Never leak a
		// different provider's key or fall back to a stale endpoint binding.
		switch {
		case s.creds != nil && s.env.ProviderName != "" && s.creds.OverrideKey(s.env.ProviderName) != "":
			childCfg.apiKey = s.creds.OverrideKey(s.env.ProviderName)
		case s.env.ProviderName != "" &&
			s.env.ProviderName == s.baseProvName &&
			s.baseURL == s.baseEndpointURL &&
			s.protocol == s.baseEndpointProto &&
			s.apiKey != "":
			childCfg.apiKey = s.apiKey
		default:
			childCfg.apiKey = ""
		}
		if childCfg.modelEntry != nil {
			entryID := strings.TrimSpace(childCfg.modelEntry.ID)
			if entryID != "" && entryID != s.model && entryID != s.modelAlias {
				childCfg.modelEntry = nil
			}
		}
	}
	if restoreThinking && s.prePlanSnap.valid {
		childCfg.thinking = string(s.prePlanSnap.thinking)
		childCfg.thinkingSet = s.prePlanSnap.thinking != ""
	} else {
		childCfg.thinking = string(s.runCfg.ThinkingLevel)
		childCfg.thinkingSet = s.runCfg.ThinkingLevel != ""
	}
	if s.env.Cwd != "" {
		childCfg.workingDir = s.env.Cwd
		childCfg.workingDirSet = true
	}
	s.persistMu.Unlock()

	if targetModel != "" {
		childCfg.model = targetModel
		childCfg.modelSet = true
		if targetModel != curModel {
			// Clear parent routing, explicit modelEntry, and API key so switching
			// ExecProfile.Model across providers never leaks the parent credential
			// or reuses the parent's custom baseURL/sampling entry.
			childCfg.provider = ""
			childCfg.providerSet = false
			childCfg.baseURL = ""
			childCfg.baseURLSet = false
			childCfg.protocol = ""
			childCfg.protocolSet = false
			childCfg.apiKey = ""
			childCfg.modelEntry = nil
		}
	}
	if targetThinking != "" {
		childCfg.thinking = targetThinking
		childCfg.thinkingSet = true
	}
	return childCfg, activeTools
}

func (s *Session) appendAndPersistUserMessage(text string) (leafID string, msgCount int, err error) {
	s.persistMu.Lock()
	defer s.persistMu.Unlock()
	return s.appendAndPersistUserMessageLocked(text)
}

func (s *Session) appendAndPersistUserMessageLocked(text string) (leafID string, msgCount int, err error) {
	um := agentcore.UserMessage{
		RoleField: agentcore.RoleUser,
		Content:   agentcore.ContentList{agentcore.NewTextContent(text)},
		Timestamp: time.Now().UnixMilli(),
	}
	s.agentCtx.Messages = append(s.agentCtx.Messages, um)
	if s.store != nil {
		if err := s.persistMessagesLocked(s.agentCtx.Messages[len(s.msgEntryIDs):]); err != nil {
			s.agentCtx.Messages = s.agentCtx.Messages[:len(s.msgEntryIDs)]
			return "", 0, err
		}
	}
	return s.leafID, len(s.agentCtx.Messages), nil
}

func (s *Session) runExistingTail(ctx context.Context, onEvent func(Event)) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	runCtx, runCancel, err := s.acquireRun(ctx)
	if err != nil {
		return "", err
	}
	return s.runContentAcquired(ctx, runCtx, runCancel, nil, runtime.StreamHandler{}, onEvent, true)
}

type planStateDelta struct {
	modeChanged  bool
	oldMode      CollaborationMode
	newMode      CollaborationMode
	draftChanged bool
	newDraft     string
	newStale     bool
}

func (s *Session) restorePlanStateLocked(st internalplan.PersistedState) planStateDelta {
	targetMode := CollaborationMode(internalplan.NormalizeMode(st.Mode))
	if validateCollaborationMode(targetMode) != nil {
		targetMode = ModeDefault
	}
	s.planMu.Lock()
	oldMode := normalizeCollaborationMode(s.planMode)
	oldDraft := s.planDraft
	oldStale := s.planDraftStale
	s.planMode = targetMode
	s.planDraft = st.Draft
	s.planDraftStale = st.DraftStale
	s.planDraftStructured = st.DraftStructured
	s.userOverrodeModelInPlan = st.UserOverrodeModel
	s.userOverrodeThinkingInPlan = st.UserOverrodeThinking
	s.planMu.Unlock()
	return planStateDelta{
		modeChanged:  oldMode != targetMode,
		oldMode:      oldMode,
		newMode:      targetMode,
		draftChanged: oldDraft != st.Draft || oldStale != st.DraftStale,
		newDraft:     st.Draft,
		newStale:     st.DraftStale,
	}
}

func (s *Session) emitPlanStateDelta(d planStateDelta) {
	if d.modeChanged {
		s.emitEvent(CollaborationModeChangedEvent{Old: d.oldMode, New: d.newMode})
	}
	if d.draftChanged {
		s.emitEvent(PlanDraftUpdatedEvent{Draft: d.newDraft, Stale: d.newStale})
	}
}
