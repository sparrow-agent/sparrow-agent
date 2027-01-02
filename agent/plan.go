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
	mode    CollaborationMode
	modeSet bool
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
	for _, o := range opts {
		if o != nil {
			var cfg planModeConfig
			o(&cfg)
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
	s.planMu.RUnlock()

	if oldMode == mode {
		s.persistMu.Unlock()
		return nil
	}

	if s.store != nil {
		if pErr := s.persistPlanStateLocked(internalplan.PersistedState{
			Mode:       internalplan.Mode(mode),
			Draft:      draft,
			DraftStale: draftStale,
		}); pErr != nil {
			s.persistMu.Unlock()
			return pErr
		}
	}

	s.planMu.Lock()
	s.planMode = mode
	s.planMu.Unlock()
	s.persistMu.Unlock()

	s.emitEvent(CollaborationModeChangedEvent{
		Old: oldMode,
		New: mode,
	})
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
	s.planMu.RUnlock()

	if oldMode != ModePlan {
		if s.store != nil {
			if pErr := s.persistPlanStateLocked(internalplan.PersistedState{
				Mode:       internalplan.ModePlan,
				Draft:      draft,
				DraftStale: draftStale,
			}); pErr != nil {
				s.persistMu.Unlock()
				return "", pErr
			}
		}
		s.planMu.Lock()
		s.planMode = ModePlan
		s.planMu.Unlock()
	}
	hasDraft := draft != ""
	s.persistMu.Unlock()

	if oldMode != ModePlan {
		s.emitEvent(CollaborationModeChangedEvent{
			Old: oldMode,
			New: ModePlan,
		})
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
	return s.runContentAcquired(ctx, runCtx, runCancel, content, runtime.StreamHandler{}, nil)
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
