package agent

import (
	"os"
	"strings"

	"github.com/sparrow-agent/sparrow-agent/config"
	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/cli"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/run"
	"github.com/sparrow-agent/sparrow-agent/internal/compaction"
	internalplan "github.com/sparrow-agent/sparrow-agent/internal/plan"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
)

// PlanProfileOptions configures automatic model and thinking-level overrides
// applied when entering Plan mode and when approving a plan for execution.
type PlanProfileOptions struct {
	PlanProfile ModelProfile `json:"plan_profile,omitempty"`
	ExecProfile ModelProfile `json:"exec_profile,omitempty"`
}

// WithPlanProfileOverride supplies a per-call Plan-phase [ModelProfile]
// override to [WithPlan] or [Session.SetCollaborationMode].
func WithPlanProfileOverride(profile ModelProfile) PlanOption {
	return func(c *planModeConfig) {
		c.profileOverride = mergeModelProfile(c.profileOverride, profile)
	}
}

func mergeModelProfile(base, override ModelProfile) ModelProfile {
	out := base
	if m := strings.TrimSpace(override.Model); m != "" {
		out.Model = m
	} else {
		out.Model = strings.TrimSpace(out.Model)
	}
	if tl := strings.TrimSpace(override.ThinkingLevel); tl != "" {
		out.ThinkingLevel = tl
	} else {
		out.ThinkingLevel = strings.TrimSpace(out.ThinkingLevel)
	}
	return out
}

func resolveEffectivePlanProfiles(appCfg *config.Config, explicit PlanProfileOptions) PlanProfileOptions {
	var base PlanProfileOptions
	if appCfg != nil {
		base.PlanProfile = ModelProfile{
			Model:         strings.TrimSpace(appCfg.Plan.Model),
			ThinkingLevel: strings.TrimSpace(appCfg.Plan.ThinkingLevel),
		}
		base.ExecProfile = ModelProfile{
			Model:         strings.TrimSpace(appCfg.Plan.ExecModel),
			ThinkingLevel: strings.TrimSpace(appCfg.Plan.ExecThinkingLevel),
		}
	}
	return PlanProfileOptions{
		PlanProfile: mergeModelProfile(base.PlanProfile, explicit.PlanProfile),
		ExecProfile: mergeModelProfile(base.ExecProfile, explicit.ExecProfile),
	}
}

type prePlanSnapshot struct {
	valid             bool
	model             string
	modelAlias        string
	provider          provider.Provider
	providerName      string
	providerExplicit  bool
	baseURL           string
	protocol          string
	thinking          agentcore.ThinkingLevel
	activeModelEntry  *config.ModelEntry
	activeImageLimits *config.ImageInputLimits
	contextWindow     int
	compaction        compaction.CompactionSettings
	temperature       *float64
	topP              *float64
}

func cloneCompactionSettings(cs compaction.CompactionSettings) compaction.CompactionSettings {
	return cs
}

func (s *Session) capturePrePlanSnapshotLocked() prePlanSnapshot {
	return prePlanSnapshot{
		valid:             true,
		model:             s.model,
		modelAlias:        s.modelAlias,
		provider:          s.env.Provider,
		providerName:      s.env.ProviderName,
		providerExplicit:  s.providerExplicit,
		baseURL:           s.baseURL,
		protocol:          s.protocol,
		thinking:          s.runCfg.ThinkingLevel,
		activeModelEntry:  cloneModelEntryPtr(s.activeModelEntry),
		activeImageLimits: cloneImageLimits(s.activeImageLimits),
		contextWindow:     s.runCfg.ContextWindow,
		compaction:        cloneCompactionSettings(s.runCfg.Compaction),
		temperature:       cloneFloatPtr(s.runCfg.Temperature),
		topP:              cloneFloatPtr(s.runCfg.TopP),
	}
}

type runtimeProfilePlan struct {
	hasModel          bool
	provider          provider.Provider
	providerName      string
	providerExplicit  bool
	baseURL           string
	protocol          string
	model             string
	modelAlias        string
	activeModelEntry  *config.ModelEntry
	activeImageLimits *config.ImageInputLimits
	contextWindow     int
	compaction        compaction.CompactionSettings
	temperature       *float64
	topP              *float64

	hasThinking bool
	thinking    agentcore.ThinkingLevel
}

// prepareRuntimeProfileLocked validates and resolves targetModel/targetThinking
// purely in memory without mutating Session state, disk config, defaultThinking,
// thinkingOverride, creds, or the session store.
func (s *Session) prepareRuntimeProfileLocked(targetModel, targetThinking string) (*runtimeProfilePlan, error) {
	targetModel = strings.TrimSpace(targetModel)
	targetThinking = strings.TrimSpace(targetThinking)
	if targetModel == "" && targetThinking == "" {
		return &runtimeProfilePlan{}, nil
	}

	plan := &runtimeProfilePlan{}
	effectiveThinking := s.runCfg.ThinkingLevel
	if targetThinking != "" {
		tl, err := run.ResolveThinkingLevel(targetThinking)
		if err != nil {
			return nil, err
		}
		plan.hasThinking = true
		plan.thinking = tl
		effectiveThinking = tl
	}

	if targetModel != "" {
		routingHint := resolveRoutingEntry(s.explicitModelEntry, s.appCfg, s.catalog, "", targetModel)
		effectiveBaseURL := s.defaultBaseURL
		effectiveProtocol := s.defaultProtocol
		resolveProv := ""
		resolveProvSet := false
		if routingHint != nil {
			entryProv, entryBaseURL, entryProtocol := cli.EffectiveEntryRouting(*routingHint, s.defaultBaseURL, s.defaultProtocol, os.Getenv)
			if entryProv != "" {
				resolveProv = entryProv
				resolveProvSet = true
			}
			effectiveBaseURL = entryBaseURL
			effectiveProtocol = entryProtocol
		}

		var (
			nextProv     provider.Provider
			nextProvName string
			pErr         error
		)
		switch {
		case routingHint != nil && strings.TrimSpace(routingHint.BaseURL) != "" && effectiveBaseURL != "":
			nextProv, nextProvName, pErr = provider.ResolveProvider(targetModel, effectiveBaseURL, effectiveProtocol, resolveProv, os.Getenv)
		case resolveProvSet && resolveProv != "":
			if _, ok := provider.LookupProviderSpec(resolveProv); ok {
				nextProv, nextProvName, pErr = provider.ResolveNamedProvider(resolveProv, targetModel, effectiveBaseURL, effectiveProtocol, os.Getenv)
			} else {
				nextProv, nextProvName, pErr = provider.ResolveProvider(targetModel, effectiveBaseURL, effectiveProtocol, resolveProv, os.Getenv)
			}
		case effectiveBaseURL != "" || effectiveProtocol != "":
			nextProv, nextProvName, pErr = provider.ResolveProvider(targetModel, effectiveBaseURL, effectiveProtocol, "", os.Getenv)
		default:
			nextProv, nextProvName, pErr = provider.ResolveProvider(targetModel, "", "", "", os.Getenv)
		}
		if pErr != nil {
			return nil, pErr
		}

		resolvedModel := provider.ResolvedModelID(nextProv, nextProvName, targetModel)
		nextAlias := modelAliasFor(targetModel, resolvedModel)
		nextEntry := resolveActiveModelEntryWithAlias(s.explicitModelEntry, s.appCfg, s.catalog, nextProvName, resolvedModel, nextAlias)
		if nextEntry == nil && routingHint != nil {
			nextEntry = cloneModelEntry(*routingHint)
		}
		resolved := resolveEffectiveModelSettings(nextEntry, s.appCfg, nextProvName, resolvedModel, effectiveThinking, s.contextWindow, s.contextWindowSet)

		plan.hasModel = true
		plan.provider = nextProv
		plan.providerName = nextProvName
		plan.providerExplicit = strings.TrimSpace(resolveProv) != ""
		plan.baseURL = effectiveBaseURL
		plan.protocol = effectiveProtocol
		plan.model = resolvedModel
		plan.modelAlias = nextAlias
		plan.activeModelEntry = nextEntry
		plan.activeImageLimits = resolved.imageLimits
		plan.contextWindow = resolved.contextWindow
		plan.compaction = resolved.compaction
		plan.temperature = resolved.temperature
		plan.topP = resolved.topP
	}

	return plan, nil
}

func (s *Session) applyRuntimeProfileLocked(plan *runtimeProfilePlan) (changed bool, ev ModelConfigChangedEvent) {
	if plan == nil {
		return false, ModelConfigChangedEvent{}
	}
	didSwitchModel := false
	if plan.hasModel {
		modelChanged := plan.model != s.model ||
			plan.modelAlias != s.modelAlias ||
			plan.providerName != s.env.ProviderName ||
			plan.baseURL != s.baseURL ||
			plan.protocol != s.protocol ||
			plan.providerExplicit != s.providerExplicit
		if modelChanged {
			changed = true
			didSwitchModel = true
			s.baseURL = plan.baseURL
			s.protocol = plan.protocol
			s.providerExplicit = plan.providerExplicit
			s.env.Provider = plan.provider
			s.env.ProviderName = plan.providerName
			s.model = plan.model
			s.modelAlias = plan.modelAlias
			s.activeModelEntry = plan.activeModelEntry
			s.activeImageLimits = plan.activeImageLimits
			s.runCfg.Provider = plan.providerName
			s.runCfg.Model = plan.model
			s.runCfg.Stream = provider.StreamFnFromProvider(plan.provider)
			s.runCfg.ContextWindow = plan.contextWindow
			s.runCfg.Compaction = plan.compaction
			if !plan.hasThinking && plan.activeModelEntry != nil {
				s.runCfg.Temperature, s.runCfg.TopP = cli.ResolveEntrySamplingParams(plan.activeModelEntry, s.runCfg.ThinkingLevel)
			} else {
				s.runCfg.Temperature = plan.temperature
				s.runCfg.TopP = plan.topP
			}
		}
	}
	if plan.hasThinking {
		if plan.thinking != s.runCfg.ThinkingLevel {
			changed = true
		}
		s.runCfg.ThinkingLevel = plan.thinking
		if !didSwitchModel && s.activeModelEntry != nil {
			s.runCfg.Temperature, s.runCfg.TopP = cli.ResolveEntrySamplingParams(s.activeModelEntry, plan.thinking)
		}
	}
	if changed {
		s.env.SetSubagentRuntime(s.model, s.env.ProviderName, s.env.Provider, s.creds, s.runCfg.ContextWindow, s.runCfg.Compaction, run.SubagentRoute{BaseURL: s.baseURL, Protocol: s.protocol, ProviderExplicit: s.providerExplicit})
		s.env.SetSubagentThinkingLevel(s.runCfg.ThinkingLevel)
		syncSubagentModelParams(&s.env, s.runCfg.Temperature, s.runCfg.TopP, s.activeImageLimits, s.activeModelEntry)
	}
	return changed, ModelConfigChangedEvent{
		Provider:      s.env.ProviderName,
		Model:         s.model,
		ThinkingLevel: string(s.runCfg.ThinkingLevel),
	}
}

func (s *Session) restorePrePlanSnapshotLocked(restoreModel, restoreThinking bool) (changed bool, ev ModelConfigChangedEvent) {
	if !s.prePlanSnap.valid || (!restoreModel && !restoreThinking) {
		return false, ModelConfigChangedEvent{}
	}
	snap := s.prePlanSnap
	didSwitchModel := false
	if restoreModel {
		modelChanged := snap.model != s.model ||
			snap.modelAlias != s.modelAlias ||
			snap.providerName != s.env.ProviderName ||
			snap.baseURL != s.baseURL ||
			snap.protocol != s.protocol ||
			snap.providerExplicit != s.providerExplicit
		if modelChanged {
			changed = true
			didSwitchModel = true
			s.baseURL = snap.baseURL
			s.protocol = snap.protocol
			s.providerExplicit = snap.providerExplicit
			s.env.Provider = snap.provider
			s.env.ProviderName = snap.providerName
			s.model = snap.model
			s.modelAlias = snap.modelAlias
			s.activeModelEntry = cloneModelEntryPtr(snap.activeModelEntry)
			s.activeImageLimits = cloneImageLimits(snap.activeImageLimits)
			s.runCfg.Provider = snap.providerName
			s.runCfg.Model = snap.model
			s.runCfg.Stream = provider.StreamFnFromProvider(snap.provider)
			s.runCfg.ContextWindow = snap.contextWindow
			s.runCfg.Compaction = snap.compaction
			s.runCfg.Temperature = cloneFloatPtr(snap.temperature)
			s.runCfg.TopP = cloneFloatPtr(snap.topP)
		}
	}
	if restoreThinking {
		if snap.thinking != s.runCfg.ThinkingLevel {
			changed = true
		}
		s.runCfg.ThinkingLevel = snap.thinking
		if !didSwitchModel && s.activeModelEntry != nil {
			s.runCfg.Temperature, s.runCfg.TopP = cli.ResolveEntrySamplingParams(s.activeModelEntry, snap.thinking)
		}
	} else if didSwitchModel && s.runCfg.ThinkingLevel != snap.thinking && s.activeModelEntry != nil {
		// When restoring only the model while keeping a manual thinking override
		// from Plan mode, recompute sampling params for the active thinking level
		// instead of carrying over snapshot params tuned for snap.thinking.
		s.runCfg.Temperature, s.runCfg.TopP = cli.ResolveEntrySamplingParams(s.activeModelEntry, s.runCfg.ThinkingLevel)
	}
	if changed {
		s.env.SetSubagentRuntime(s.model, s.env.ProviderName, s.env.Provider, s.creds, s.runCfg.ContextWindow, s.runCfg.Compaction, run.SubagentRoute{BaseURL: s.baseURL, Protocol: s.protocol, ProviderExplicit: s.providerExplicit})
		s.env.SetSubagentThinkingLevel(s.runCfg.ThinkingLevel)
		syncSubagentModelParams(&s.env, s.runCfg.Temperature, s.runCfg.TopP, s.activeImageLimits, s.activeModelEntry)
	}
	return changed, ModelConfigChangedEvent{
		Provider:      s.env.ProviderName,
		Model:         s.model,
		ThinkingLevel: string(s.runCfg.ThinkingLevel),
	}
}

func (s *Session) markUserPlanOverride(modelChanged, thinkingChanged bool) {
	if !modelChanged && !thinkingChanged {
		return
	}
	s.persistMu.Lock()
	defer s.persistMu.Unlock()

	s.planMu.RLock()
	inPlan := s.planMode == ModePlan
	curDraft := s.planDraft
	curStale := s.planDraftStale
	curStruct := s.planDraftStructured
	overModel := s.userOverrodeModelInPlan
	overThink := s.userOverrodeThinkingInPlan
	s.planMu.RUnlock()
	if !inPlan {
		return
	}
	nextModel := overModel || modelChanged
	nextThink := overThink || thinkingChanged
	if nextModel == overModel && nextThink == overThink {
		return
	}
	if s.store != nil {
		if err := s.persistPlanStateLocked(internalplan.PersistedState{
			Mode:                 internalplan.ModePlan,
			Draft:                curDraft,
			DraftStale:           curStale,
			DraftStructured:      curStruct,
			UserOverrodeModel:    nextModel,
			UserOverrodeThinking: nextThink,
		}); err != nil {
			return
		}
	}
	s.planMu.Lock()
	s.userOverrodeModelInPlan = nextModel
	s.userOverrodeThinkingInPlan = nextThink
	s.planMu.Unlock()
}

// resolvePlanExitProfileDecision decides per dimension whether exiting Plan
// mode applies an explicit exec override, restores prePlanSnap, or leaves the
// current user-overridden value intact.
func (s *Session) resolvePlanExitProfileDecisionLocked(execProfile ModelProfile) (targetModel string, restoreModel bool, targetThinking string, restoreThinking bool) {
	s.planMu.RLock()
	overModel := s.userOverrodeModelInPlan
	overThink := s.userOverrodeThinkingInPlan
	s.planMu.RUnlock()

	if m := strings.TrimSpace(execProfile.Model); m != "" {
		targetModel = m
	} else if !overModel && s.prePlanSnap.valid {
		restoreModel = true
	}
	if tl := strings.TrimSpace(execProfile.ThinkingLevel); tl != "" {
		targetThinking = tl
	} else if !overThink && s.prePlanSnap.valid {
		restoreThinking = true
	}
	return targetModel, restoreModel, targetThinking, restoreThinking
}
