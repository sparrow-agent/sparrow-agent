// This file defines LiveConfig, the mutable run configuration a control command
// may change mid-session. It was moved verbatim from cmd/sparrow (the former
// liveRunConfig) and exported so the run, repl, btw, status and goal
// subpackages can read and mutate it through the Host contract. The run closure
// reads it on every prompt, so a /model switch takes effect on the next turn.
// It carries no lock: it is read and written only on the REPL's single main
// goroutine (slash actions and the run are both invoked synchronously from the
// REPL loop, never concurrently).
package cli

import (
	"fmt"
	"strconv"
	"time"

	pubconfig "github.com/sparrow-agent/sparrow-agent/config"
	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/config"
	"github.com/sparrow-agent/sparrow-agent/internal/compaction"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
)

// PrePlanBaseline captures the route identity active immediately before
// entering Plan mode so SyncSession keeps persisted headers on the baseline
// for any dimension the user did not manually override.
type PrePlanBaseline struct {
	Model         string
	ProviderName  string
	ThinkingLevel agentcore.ThinkingLevel
	Protocol      string
	BaseURL       string
	Connection    string
	OverrideModel bool
	OverrideThink bool
}

// LiveConfig is the mutable run configuration a control command may change
// mid-session.
type LiveConfig struct {
	Model            string
	ProviderName     string
	ProviderExplicit bool
	Provider         provider.Provider
	BaseURL          string
	Protocol         string
	// DefaultBaseURL and DefaultProtocol capture the startup top-level/CLI
	// base_url and protocol so switching away from an entry-scoped [[models]]
	// item restores the startup baseline instead of leaking the old entry's URL.
	DefaultBaseURL  string
	DefaultProtocol string
	// ConfiguredModels holds the normalized [[models]] entries from config.toml.
	ConfiguredModels []config.ModelConfig
	// DefaultModel is the configured startup default model id marked "default"
	// in model listings and pickers.
	DefaultModel string
	// ActiveCredential is the named credential reference of the active [[models]]
	// entry (if any), used for status reporting.
	ActiveCredential string
	// EntryScoped is true when the active model came from a [[models]] entry,
	// so switching to a heuristic model restores DefaultBaseURL/DefaultProtocol.
	EntryScoped bool
	// ThinkingLevel is the reasoning-effort level applied to each turn. It is
	// seeded from the resolved config chain and read on every prompt.
	ThinkingLevel agentcore.ThinkingLevel
	// ConfigPath is the config.toml path used by persistent live commands.
	// Empty disables persistence for embedders and headless consumers.
	ConfigPath string
	// ThinkingLevelOverride holds an explicit CLI `--thinking-level` override,
	// which wins over [[models]].thinking_level and top-level/default settings
	// when switching models. An explicit in-session `/think` (`/effort`) clears
	// it so the user's new choice is not reverted on subsequent model switches.
	ThinkingLevelOverride agentcore.ThinkingLevel
	// DefaultThinkingLevel holds the fallback thinking level (resolved from
	// top-level config.toml / env / project / built-in default), applied when
	// switching to a model without its own [[models]].thinking_level. An
	// explicit in-session `/think` (`/effort`) updates this session baseline.
	DefaultThinkingLevel agentcore.ThinkingLevel
	// ContextWindow is the model's total context-token budget, used to gate
	// automatic compaction. When 0 the window is unknown and auto-compaction is
	// disabled; the REPL seeds it with a conservative default so long sessions
	// still compact rather than overflow.
	ContextWindow int
	// ContextWindowOverride holds an explicit CLI `--context-window` override
	// (>0 when set), which wins over [[models]], built-in presets, and config.
	ContextWindowOverride int
	// DefaultContextWindow holds the top-level config.toml `context_window`
	// fallback (>0 when set), applied when neither CLI, [[models]], nor a
	// built-in preset specifies a window.
	DefaultContextWindow int
	// MaxContext is the resolved [compaction].max_context setting (unset by default).
	MaxContext config.MaxContext
	// CheckpointReserved is the configured [checkpoint].reserved budget (unset by default).
	CheckpointReserved config.IntOrString
	// ActiveModelEntry holds a deep copy of the active [[models]] entry (if any),
	// preserving per-model sampling/compaction/image-limit overrides even after
	// model ID canonicalization.
	ActiveModelEntry *config.ModelConfig

	// Plan holds optional dual-stage Plan/Exec model profile settings from [plan].
	Plan pubconfig.PlanSettings

	// PrePlanHeader records the pre-Plan baseline route so SyncSession never
	// leaks automatic Plan-mode model/thinking switches into persisted headers.
	PrePlanHeader *PrePlanBaseline

	// FetchedModels is the online model catalog pulled from the live provider's
	// endpoint by an explicit "/models fetch" (issue #566), sorted and
	// deduplicated. It is session-lifetime state: /model prefers it over the
	// heuristic chain for ids it contains (so a fetched id stays on the gateway
	// that serves it) and /models fetch refreshes it. Nil until the first
	// successful fetch; never persisted.
	FetchedModels []string
	FetchedAt     time.Time

	// OnModelSwitch is invoked after SwitchModel or /think (/effort) succeeds so
	// drivers can keep dependent runtime components (e.g. task sub-agents'
	// runtime config and thinking level) synced with live.
	OnModelSwitch func(live *LiveConfig, creds *provider.CredentialStore)
}

// NewCredentialStore builds a CredentialStore seeded with the startup/active
// API key override from CLI or config.toml.
func NewCredentialStore(providerName, apiKey, apiKeySource, activeCredential string) *provider.CredentialStore {
	creds := provider.NewCredentialStore(nil)
	if activeCredential != "" {
		creds.SetActiveOverride(providerName, apiKey, apiKeySource)
	} else if apiKey != "" {
		creds.SetOverrideWithSource(providerName, apiKey, apiKeySource)
	}
	return creds
}

// LiveConfigParams carries the startup fields needed to assemble a LiveConfig
// across the TUI and REPL front-ends.
type LiveConfigParams struct {
	Model                 string
	ProviderName          string
	ProviderExplicit      bool
	Provider              provider.Provider
	BaseURL               string
	Protocol              string
	DefaultBaseURL        string
	DefaultProtocol       string
	Models                []config.ModelConfig
	DefaultModel          string
	ActiveCredential      string
	EntryScoped           bool
	ThinkingLevel         agentcore.ThinkingLevel
	ThinkingLevelOverride agentcore.ThinkingLevel
	DefaultThinkingLevel  agentcore.ThinkingLevel
	ContextWindow         int
	ContextWindowOverride int
	DefaultContextWindow  int
	MaxContext            config.MaxContext
	CheckpointReserved    config.IntOrString
	ActiveModelEntry      *config.ModelConfig
	Plan                  pubconfig.PlanSettings
	OnModelSwitch         func(*LiveConfig, *provider.CredentialStore)
}

// NewLiveConfig builds a LiveConfig from p, resolving EntryScoped and the
// initial ContextWindow using the shared model-lookup and window precedence.
func NewLiveConfig(p LiveConfigParams) *LiveConfig {
	var activeEntry *config.ModelConfig
	if p.ActiveModelEntry != nil {
		activeEntry = CloneModelEntry(p.ActiveModelEntry)
	} else if entry, matched := config.LookupModel(p.Models, p.Model); matched {
		activeEntry = CloneModelEntry(&entry)
	}
	entryScoped := p.EntryScoped || activeEntry != nil
	thinking := p.ThinkingLevel
	if thinking == "" {
		var entryThinking agentcore.ThinkingLevel
		if activeEntry != nil {
			if lvl, err := config.ParseThinkingLevel(activeEntry.ThinkingLevel); err == nil {
				entryThinking = agentcore.ThinkingLevel(lvl)
			}
		}
		thinking = ResolveModelThinkingLevel(p.ThinkingLevelOverride, entryThinking, p.DefaultThinkingLevel)
	}
	ctxWindow := p.ContextWindow
	if ctxWindow <= 0 {
		entryWindow := 0
		if activeEntry != nil {
			entryWindow, _ = activeEntry.ContextWindow.ResolveContextWindow()
		}
		ctxWindow = ResolveContextWindow(p.ContextWindowOverride, entryWindow, p.ProviderName, p.Model, p.DefaultContextWindow)
	}
	return &LiveConfig{
		Model:                 p.Model,
		ProviderName:          p.ProviderName,
		ProviderExplicit:      p.ProviderExplicit,
		Provider:              p.Provider,
		BaseURL:               p.BaseURL,
		Protocol:              p.Protocol,
		DefaultBaseURL:        p.DefaultBaseURL,
		DefaultProtocol:       p.DefaultProtocol,
		ConfiguredModels:      p.Models,
		DefaultModel:          p.DefaultModel,
		ActiveCredential:      p.ActiveCredential,
		EntryScoped:           entryScoped,
		ThinkingLevel:         thinking,
		ThinkingLevelOverride: p.ThinkingLevelOverride,
		DefaultThinkingLevel:  p.DefaultThinkingLevel,
		ContextWindow:         ctxWindow,
		ContextWindowOverride: p.ContextWindowOverride,
		DefaultContextWindow:  p.DefaultContextWindow,
		MaxContext:            p.MaxContext,
		CheckpointReserved:    p.CheckpointReserved,
		ActiveModelEntry:      activeEntry,
		Plan:                  p.Plan,
		OnModelSwitch:         p.OnModelSwitch,
	}
}

// ResolveModelThinkingLevel resolves the effective reasoning-effort level for
// a model following the precedence:
//
//	cliOverride (--thinking-level)
//	  > entryLevel ([[models]].thinking_level)
//	  > defaultLevel (top-level config / env / project / built-in default)
func ResolveModelThinkingLevel(cliOverride, entryLevel, defaultLevel agentcore.ThinkingLevel) agentcore.ThinkingLevel {
	if cliOverride != "" {
		return cliOverride
	}
	if entryLevel != "" {
		return entryLevel
	}
	return defaultLevel
}

// DefaultContextWindow is the fallback context-token budget used when a model's
// true window is unknown. It is deliberately large so auto-compaction only fires
// on genuinely long sessions (threshold = window - ReserveTokens), never on
// ordinary short exchanges.
const DefaultContextWindow = 128000

// ResolveContextWindow resolves the effective context window for (providerName,
// modelID) following the precedence:
//
//	cliOverride (--context-window)
//	  > entryWindow ([[models]].context_window)
//	  > provider.LookupPresetContextWindow(providerName, modelID)
//	  > topLevelDefault (config.toml context_window)
//	  > DefaultContextWindow (128000)
func ResolveContextWindow(cliOverride, entryWindow int, providerName, modelID string, topLevelDefault int) int {
	if cliOverride > 0 {
		return cliOverride
	}
	if entryWindow > 0 {
		return entryWindow
	}
	if w := provider.LookupPresetContextWindow(providerName, modelID); w > 0 {
		return w
	}
	if topLevelDefault > 0 {
		return topLevelDefault
	}
	return DefaultContextWindow
}

// EffectiveCompactionSettings builds CompactionSettings for contextWindow with
// maxCtx resolved and applied when set.
func EffectiveCompactionSettings(contextWindow int, maxCtx config.MaxContext) compaction.CompactionSettings {
	return ResolveCompactionSettings(contextWindow, maxCtx, config.IntOrString{}, nil)
}

// CompactionSettings returns the effective CompactionSettings for the current
// LiveConfig (applying [[models]].compaction > global [compaction]/[checkpoint]
// > built-in default against ContextWindow).
func (l *LiveConfig) CompactionSettings() compaction.CompactionSettings {
	if l == nil {
		return compaction.DefaultCompactionSettings
	}
	var entryComp *pubconfig.CompactionBudget
	if l.ActiveModelEntry != nil {
		entryComp = l.ActiveModelEntry.Compaction
	}
	return ResolveCompactionSettings(l.ContextWindow, l.MaxContext, l.CheckpointReserved, entryComp)
}

// SamplingParams returns cloned Temperature and TopP overrides for the active
// model entry at the current ThinkingLevel. Nil-safe.
func (l *LiveConfig) SamplingParams() (temperature *float64, topP *float64) {
	if l == nil {
		return nil, nil
	}
	return ResolveEntrySamplingParams(l.ActiveModelEntry, l.ThinkingLevel)
}

// ImageLimits returns a cloned copy of the active model entry's image limits,
// or nil when unset. Nil-safe.
func (l *LiveConfig) ImageLimits() *pubconfig.ImageInputLimits {
	if l == nil || l.ActiveModelEntry == nil {
		return nil
	}
	return CloneImageLimits(l.ActiveModelEntry.ImageLimits)
}

// StreamFn returns a provider StreamFn wrapped with the active model entry's
// outbound image limits (zero-cost passthrough when unset). Nil-safe.
func (l *LiveConfig) StreamFn() provider.StreamFn {
	if l == nil {
		return nil
	}
	return WithOutputSettings(WrapStreamWithImageLimits(provider.StreamFnFromProvider(l.Provider), l.ImageLimits()), l.ActiveModelEntry)
}

// FormatTokenCount formats a token count compactly (e.g. 1000000 -> "1M",
// 1500000 -> "1.5M", 200000 -> "200K") for model pickers and listings.
func FormatTokenCount(n int) string {
	if n <= 0 {
		return "0"
	}
	if n >= 1_000_000 {
		if n%1_000_000 == 0 {
			return fmt.Sprintf("%dM", n/1_000_000)
		}
		if n%100_000 == 0 {
			return fmt.Sprintf("%.1fM", float64(n)/1_000_000)
		}
	}
	if n >= 1_000 && n%1_000 == 0 {
		return fmt.Sprintf("%dK", n/1_000)
	}
	return strconv.Itoa(n)
}
