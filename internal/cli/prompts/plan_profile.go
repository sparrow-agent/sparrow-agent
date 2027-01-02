package prompts

import (
	"fmt"
	"strings"
	"time"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/cli"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/config"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
)

type prePlanSnapshot struct {
	valid            bool
	model            string
	providerName     string
	providerExplicit bool
	provider         provider.Provider
	baseURL          string
	protocol         string
	activeCredential string
	entryScoped      bool
	thinkingLevel    agentcore.ThinkingLevel
	contextWindow    int
	activeModelEntry *config.ModelConfig
	fetchedModels    []string
	fetchedAt        time.Time
	credOverrideKey  string
	credOverrideProv string
}

// PlanProfileSwitcher holds the in-memory pre-plan model/thinking snapshot for
// one interactive TUI/REPL session and applies [plan] dual-stage model profiles
// without touching config.toml, DefaultThinkingLevel, or ThinkingLevelOverride.
type PlanProfileSwitcher struct {
	snap prePlanSnapshot
}

// Reset discards any saved pre-plan snapshot without mutating live config.
func (p *PlanProfileSwitcher) Reset() {
	if p != nil {
		p.snap = prePlanSnapshot{}
	}
}

func capturePrePlanSnapshot(live *cli.LiveConfig, creds *provider.CredentialStore) prePlanSnapshot {
	if live == nil {
		return prePlanSnapshot{}
	}
	var fetched []string
	if len(live.FetchedModels) > 0 {
		fetched = append([]string(nil), live.FetchedModels...)
	}
	var overrideKey, overrideProv string
	if creds != nil && live.ProviderName != "" {
		overrideProv = live.ProviderName
		overrideKey = creds.OverrideKey(live.ProviderName)
	}
	return prePlanSnapshot{
		valid:            true,
		model:            live.Model,
		providerName:     live.ProviderName,
		providerExplicit: live.ProviderExplicit,
		provider:         live.Provider,
		baseURL:          live.BaseURL,
		protocol:         live.Protocol,
		activeCredential: live.ActiveCredential,
		entryScoped:      live.EntryScoped,
		thinkingLevel:    live.ThinkingLevel,
		contextWindow:    live.ContextWindow,
		activeModelEntry: cli.CloneModelEntry(live.ActiveModelEntry),
		fetchedModels:    fetched,
		fetchedAt:        live.FetchedAt,
		credOverrideKey:  overrideKey,
		credOverrideProv: overrideProv,
	}
}

func restoreSnapshotFields(live *cli.LiveConfig, creds *provider.CredentialStore, snap prePlanSnapshot, restoreModel, restoreThinking bool) bool {
	if live == nil || !snap.valid || (!restoreModel && !restoreThinking) {
		return false
	}
	changed := false
	if restoreModel {
		if live.Model != snap.model ||
			live.ProviderName != snap.providerName ||
			live.BaseURL != snap.baseURL ||
			live.Protocol != snap.protocol ||
			live.ProviderExplicit != snap.providerExplicit {
			changed = true
		}
		live.Model = snap.model
		live.ProviderName = snap.providerName
		live.ProviderExplicit = snap.providerExplicit
		live.Provider = snap.provider
		live.BaseURL = snap.baseURL
		live.Protocol = snap.protocol
		live.ActiveCredential = snap.activeCredential
		live.EntryScoped = snap.entryScoped
		live.ContextWindow = snap.contextWindow
		live.ActiveModelEntry = cli.CloneModelEntry(snap.activeModelEntry)
		if len(snap.fetchedModels) > 0 {
			live.FetchedModels = append([]string(nil), snap.fetchedModels...)
		} else {
			live.FetchedModels = nil
		}
		live.FetchedAt = snap.fetchedAt
		if creds != nil && snap.credOverrideProv != "" {
			if snap.credOverrideKey != "" {
				creds.SetActiveOverride(snap.credOverrideProv, snap.credOverrideKey, "pre-plan snapshot")
			} else {
				creds.ClearActiveOverride()
			}
		}
	}
	if restoreThinking {
		if live.ThinkingLevel != snap.thinkingLevel {
			changed = true
		}
		live.ThinkingLevel = snap.thinkingLevel
	}
	return changed
}

// applyInMemoryProfile switches live to modelID/thinkingRaw without mutating
// DefaultThinkingLevel, ThinkingLevelOverride, or config.toml. On error it
// rolls live back to orig.
func applyInMemoryProfile(live *cli.LiveConfig, creds *provider.CredentialStore, modelID, thinkingRaw string) (bool, error) {
	if live == nil {
		return false, nil
	}
	modelID = strings.TrimSpace(modelID)
	thinkingRaw = strings.TrimSpace(thinkingRaw)
	if modelID == "" && thinkingRaw == "" {
		return false, nil
	}

	var parsedThinking agentcore.ThinkingLevel
	if thinkingRaw != "" {
		lvl, err := config.ParseThinkingLevel(thinkingRaw)
		if err != nil {
			return false, fmt.Errorf("plan profile thinking_level: %w", err)
		}
		parsedThinking = agentcore.ThinkingLevel(lvl)
	}

	orig := capturePrePlanSnapshot(live, creds)
	origDefaultThinking := live.DefaultThinkingLevel
	origThinkingOverride := live.ThinkingLevelOverride
	origOnSwitch := live.OnModelSwitch
	live.OnModelSwitch = nil
	defer func() {
		live.DefaultThinkingLevel = origDefaultThinking
		live.ThinkingLevelOverride = origThinkingOverride
		live.OnModelSwitch = origOnSwitch
	}()

	changed := false
	if modelID != "" && modelID != live.Model {
		msg, ok := SwitchModel(live, creds, modelID)
		if !ok {
			restoreSnapshotFields(live, creds, orig, true, true)
			return false, fmt.Errorf("%s", msg)
		}
		changed = true
	}
	if parsedThinking != "" {
		if live.ThinkingLevel != parsedThinking {
			changed = true
		}
		live.ThinkingLevel = parsedThinking
	} else if changed && orig.thinkingLevel != "" {
		live.ThinkingLevel = orig.thinkingLevel
	}
	if changed && origOnSwitch != nil {
		origOnSwitch(live, creds)
	}
	return changed, nil
}

// ApplyPlanEnter captures a pre-plan snapshot and applies [plan].model /
// [plan].thinking_level purely in memory. Failure leaves live untouched.
func (p *PlanProfileSwitcher) ApplyPlanEnter(live *cli.LiveConfig, creds *provider.CredentialStore, overrodeModel, overrodeThinking bool) (bool, error) {
	if live == nil {
		return false, nil
	}
	targetModel := strings.TrimSpace(live.Plan.Model)
	targetThink := strings.TrimSpace(live.Plan.ThinkingLevel)
	if overrodeModel {
		targetModel = ""
	}
	if overrodeThinking {
		targetThink = ""
	}
	snap := capturePrePlanSnapshot(live, creds)
	changed, err := applyInMemoryProfile(live, creds, targetModel, targetThink)
	if err != nil {
		return false, err
	}
	if p != nil {
		p.snap = snap
	}
	conn := ""
	if snap.activeModelEntry != nil {
		conn = snap.activeModelEntry.ID
	}
	live.PrePlanHeader = &cli.PrePlanBaseline{
		Model:         snap.model,
		ProviderName:  snap.providerName,
		ThinkingLevel: snap.thinkingLevel,
		Protocol:      snap.protocol,
		BaseURL:       snap.baseURL,
		Connection:    conn,
		OverrideModel: overrodeModel,
		OverrideThink: overrodeThinking,
	}
	return changed, nil
}

// ApplyPlanExit restores unmodified dimensions from the pre-plan snapshot.
func (p *PlanProfileSwitcher) ApplyPlanExit(live *cli.LiveConfig, creds *provider.CredentialStore, overrodeModel, overrodeThinking bool) bool {
	if p == nil || live == nil || !p.snap.valid {
		if p != nil {
			p.snap = prePlanSnapshot{}
		}
		if live != nil {
			live.PrePlanHeader = nil
		}
		return false
	}
	changed := restoreSnapshotFields(live, creds, p.snap, !overrodeModel, !overrodeThinking)
	p.snap = prePlanSnapshot{}
	live.PrePlanHeader = nil
	if changed && live.OnModelSwitch != nil {
		live.OnModelSwitch(live, creds)
	}
	return changed
}

// ApplyPlanApprove applies [plan].exec_model / [plan].exec_thinking_level per
// dimension, falling back to restoring the pre-plan snapshot for any dimension
// that was neither configured in exec_* nor manually overridden in Plan mode.
func (p *PlanProfileSwitcher) ApplyPlanApprove(live *cli.LiveConfig, creds *provider.CredentialStore, overrodeModel, overrodeThinking bool) (bool, error) {
	if live == nil {
		if p != nil {
			p.snap = prePlanSnapshot{}
		}
		return false, nil
	}
	execModel := strings.TrimSpace(live.Plan.ExecModel)
	execThink := strings.TrimSpace(live.Plan.ExecThinkingLevel)

	if execThink != "" {
		if _, err := config.ParseThinkingLevel(execThink); err != nil {
			return false, fmt.Errorf("plan exec_thinking_level: %w", err)
		}
	}

	var snap prePlanSnapshot
	if p != nil {
		snap = p.snap
	}
	restoreModel := execModel == "" && !overrodeModel && snap.valid
	restoreThink := execThink == "" && !overrodeThinking && snap.valid

	before := capturePrePlanSnapshot(live, creds)
	origOnSwitch := live.OnModelSwitch
	live.OnModelSwitch = nil
	restoreSnapshotFields(live, creds, snap, restoreModel, restoreThink)
	live.OnModelSwitch = origOnSwitch

	if _, err := applyInMemoryProfile(live, creds, execModel, execThink); err != nil {
		restoreSnapshotFields(live, creds, before, true, true)
		return false, err
	}

	changed := before.model != live.Model ||
		before.providerName != live.ProviderName ||
		before.thinkingLevel != live.ThinkingLevel ||
		before.baseURL != live.BaseURL ||
		before.protocol != live.Protocol
	if p != nil {
		p.snap = prePlanSnapshot{}
	}
	live.PrePlanHeader = nil
	if changed && live.OnModelSwitch != nil {
		live.OnModelSwitch(live, creds)
	}
	return changed, nil
}

// PlanProfileRollback stores the pre-approval switcher snapshot, live config
// fields, and PrePlanHeader so callers can roll back ApplyPlanApprove if a
// follow-up step (such as creating a fresh session) fails.
type PlanProfileRollback struct {
	snap       prePlanSnapshot
	liveBefore prePlanSnapshot
	header     *cli.PrePlanBaseline
}

// CaptureRollback captures the current PlanProfileSwitcher state, live config
// fields, and PrePlanHeader before ApplyPlanApprove runs.
func (p *PlanProfileSwitcher) CaptureRollback(live *cli.LiveConfig, creds *provider.CredentialStore) PlanProfileRollback {
	var rb PlanProfileRollback
	if p != nil {
		rb.snap = p.snap
	}
	rb.liveBefore = capturePrePlanSnapshot(live, creds)
	if live != nil && live.PrePlanHeader != nil {
		h := *live.PrePlanHeader
		rb.header = &h
	}
	return rb
}

// RestoreRollback reverts the switcher snapshot, live config fields, and
// PrePlanHeader captured by CaptureRollback.
func (p *PlanProfileSwitcher) RestoreRollback(live *cli.LiveConfig, creds *provider.CredentialStore, rb PlanProfileRollback) {
	if p != nil {
		p.snap = rb.snap
	}
	if live == nil {
		return
	}
	if rb.header != nil {
		h := *rb.header
		live.PrePlanHeader = &h
	} else {
		live.PrePlanHeader = nil
	}
	restoreSnapshotFields(live, creds, rb.liveBefore, true, true)
	if live.OnModelSwitch != nil {
		live.OnModelSwitch(live, creds)
	}
}

// EffectivePlanExecSummary returns a concise display label describing the
// configured [plan].exec_* settings for the TUI approval modal.
func EffectivePlanExecSummary(live *cli.LiveConfig) string {
	if live == nil {
		return ""
	}
	var parts []string
	if em := strings.TrimSpace(live.Plan.ExecModel); em != "" {
		parts = append(parts, "exec: "+em)
	}
	if et := strings.TrimSpace(live.Plan.ExecThinkingLevel); et != "" {
		parts = append(parts, "thinking: "+et)
	}
	return strings.Join(parts, " · ")
}
