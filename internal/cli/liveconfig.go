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

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/config"
	"github.com/sparrow-agent/sparrow-agent/internal/compaction"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
)

// LiveConfig is the mutable run configuration a control command may change
// mid-session.
type LiveConfig struct {
	Model        string
	ProviderName string
	Provider     provider.Provider
	BaseURL      string
	Protocol     string
	// DefaultBaseURL and DefaultProtocol capture the startup top-level/CLI
	// base_url and protocol so switching away from an entry-scoped [[models]]
	// item restores the startup baseline instead of leaking the old entry's URL.
	DefaultBaseURL  string
	DefaultProtocol string
	// ConfiguredModels holds the normalized [[models]] entries from config.toml.
	ConfiguredModels []config.ModelConfig
	// ActiveCredential is the named credential reference of the active [[models]]
	// entry (if any), used for status reporting.
	ActiveCredential string
	// EntryScoped is true when the active model came from a [[models]] entry,
	// so switching to a heuristic model restores DefaultBaseURL/DefaultProtocol.
	EntryScoped bool
	// ThinkingLevel is the reasoning-effort level applied to each turn. It is
	// seeded from the resolved config chain and read on every prompt.
	ThinkingLevel agentcore.ThinkingLevel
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

	// FetchedModels is the online model catalog pulled from the live provider's
	// endpoint by an explicit "/models fetch" (issue #566), sorted and
	// deduplicated. It is session-lifetime state: /model prefers it over the
	// heuristic chain for ids it contains (so a fetched id stays on the gateway
	// that serves it) and /models fetch refreshes it. Nil until the first
	// successful fetch; never persisted.
	FetchedModels []string
	FetchedAt     time.Time

	// OnModelSwitch is invoked after SwitchModel succeeds so drivers can keep
	// dependent runtime components (e.g. task sub-agents) synced with live.
	OnModelSwitch func(live *LiveConfig, creds *provider.CredentialStore)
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
	s := compaction.DefaultCompactionSettings
	if maxCtx.IsSet() && contextWindow > 0 {
		s.MaxContext = maxCtx.Resolve(contextWindow)
	}
	return s
}

// CompactionSettings returns the effective CompactionSettings for the current
// LiveConfig (applying MaxContext against ContextWindow when configured).
func (l *LiveConfig) CompactionSettings() compaction.CompactionSettings {
	if l == nil {
		return compaction.DefaultCompactionSettings
	}
	return EffectiveCompactionSettings(l.ContextWindow, l.MaxContext)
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
