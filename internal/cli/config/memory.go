// Memory/checkpoint/compaction config aliases and helpers delegating to the
// public github.com/sparrow-agent/sparrow-agent/config package.
package config

import pubconfig "github.com/sparrow-agent/sparrow-agent/config"

// Built-in defaults for the [memory] table.
const (
	DefaultMemoryEnabled           = pubconfig.DefaultMemoryEnabled
	DefaultMemoryReconcileOnSearch = pubconfig.DefaultMemoryReconcileOnSearch
	DefaultMemorySearchScoreFloor  = pubconfig.DefaultMemorySearchScoreFloor
	DefaultMemoryCCIndex           = pubconfig.DefaultMemoryCCIndex
)

// DefaultCheckpointThresholds is the built-in compaction trigger ladder as
// percentage strings.
func DefaultCheckpointThresholds() []string {
	return pubconfig.DefaultCheckpointThresholds()
}

// MemoryConfig is the [memory] TOML table, aliased to config.MemorySettings.
type MemoryConfig = pubconfig.MemorySettings

// ResolvedMemory is MemoryConfig with defaults applied, aliased to
// config.ResolvedMemory.
type ResolvedMemory = pubconfig.ResolvedMemory

// IntOrString accepts either a TOML/JSON integer or string, aliased to
// config.IntOrString.
type IntOrString = pubconfig.IntOrString

// CheckpointConfig is the [checkpoint] TOML table, aliased to
// config.CheckpointSettings.
type CheckpointConfig = pubconfig.CheckpointSettings

// CompactionConfig is the [compaction] TOML table, aliased to
// config.CompactionSettings.
type CompactionConfig = pubconfig.CompactionSettings

// MaxContext is a parsed compaction.max_context value, aliased to
// config.MaxContext.
type MaxContext = pubconfig.MaxContext

// MemorySettings bundles the resolved [memory]/[checkpoint]/[compaction]
// config, aliased to config.ResolvedMemorySettings.
type MemorySettings = pubconfig.ResolvedMemorySettings

// ParseContextWindow parses an integer or K/M-suffixed context-window size.
func ParseContextWindow(s string) (int, error) {
	return pubconfig.ParseContextWindow(s)
}

// ParseThresholdFraction parses a percentage string like "80%" into (0,1].
func ParseThresholdFraction(s string) (float64, bool) {
	return pubconfig.ParseThresholdFraction(s)
}

// ParseMaxContext parses an accepted max_context string form.
func ParseMaxContext(s string) (MaxContext, error) {
	return pubconfig.ParseMaxContext(s)
}
