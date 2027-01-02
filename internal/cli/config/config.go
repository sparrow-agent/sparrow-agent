// Package config implements sparrow's optional user config file by reusing the
// public github.com/sparrow-agent/sparrow-agent/config package so CLI and SDK
// share one schema, validation logic, and atomic storage implementation.
//
// Values in the file replace sparrow's built-in defaults, but an explicit
// command-line flag always wins over the file:
//
//	command-line flag > config.toml > built-in default
//
// A missing file is not an error (defaults apply); a malformed file is surfaced
// to the caller so it can warn rather than silently ignore user intent.
package config

import (
	"strings"

	pubconfig "github.com/sparrow-agent/sparrow-agent/config"
)

// FileConfig is the on-disk shape of config.toml, aliased to the public
// config.Config type.
type FileConfig = pubconfig.Config

// ModelConfig is one `[[models]]` entry in config.toml, aliased to the public
// config.ModelEntry type.
type ModelConfig = pubconfig.ModelEntry

// DreamConfig is the [dream] TOML table for /dream memory consolidation,
// aliased to the public config.DreamSettings type.
type DreamConfig = pubconfig.DreamSettings

// ReviewConfig is the [review] TOML table for automatic delivery verification,
// aliased to the public config.ReviewConfig type.
type ReviewConfig = pubconfig.ReviewConfig

// PlanSettings is the [plan] TOML table for dual-phase Plan/Exec model and
// reasoning-effort overrides, aliased to the public config.PlanSettings type.
type PlanSettings = pubconfig.PlanSettings

// RecapConfig is the [recap] TOML table for automatic session recaps,
// aliased to the public config.RecapSettings type.
type RecapConfig = pubconfig.RecapSettings

// DefaultRecapIdleSeconds is how long the model must stay idle after a finished
// turn before an automatic recap is requested, unless [recap] idle_seconds
// overrides it.
const DefaultRecapIdleSeconds = pubconfig.DefaultRecapIdleSeconds

// ParseThinkingLevel validates a configured reasoning-effort level
// (off|minimal|low|medium|high|xhigh|max). Empty/whitespace input returns
// ("", nil) so callers can treat an absent field as "use default".
func ParseThinkingLevel(s string) (string, error) {
	return pubconfig.ParseThinkingLevel(s)
}

// NormalizeModels trims fields on each configured model entry, drops entries
// with an empty ID, and deduplicates by ID while preserving declaration order
// (first entry wins).
func NormalizeModels(models []ModelConfig) []ModelConfig {
	if len(models) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(models))
	out := make([]ModelConfig, 0, len(models))
	for _, m := range models {
		id := strings.TrimSpace(m.ID)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		cw := m.ContextWindow
		if cw.Set && !cw.IsInt {
			cw.Str = strings.TrimSpace(cw.Str)
			if cw.Str == "" {
				cw = IntOrString{}
			}
		}
		entry := m
		entry.ID = id
		entry.Label = strings.TrimSpace(m.Label)
		entry.Badge = strings.TrimSpace(m.Badge)
		entry.Provider = strings.TrimSpace(m.Provider)
		entry.BaseURL = strings.TrimSpace(m.BaseURL)
		entry.Protocol = strings.TrimSpace(m.Protocol)
		entry.Credential = strings.TrimSpace(m.Credential)
		entry.ThinkingLevel = strings.TrimSpace(m.ThinkingLevel)
		entry.ContextWindow = cw
		out = append(out, entry)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// LookupModel returns the first configured ModelConfig matching id (trimmed).
func LookupModel(models []ModelConfig, id string) (ModelConfig, bool) {
	target := strings.TrimSpace(id)
	if target == "" {
		return ModelConfig{}, false
	}
	for _, m := range models {
		if strings.TrimSpace(m.ID) == target {
			return m, true
		}
	}
	return ModelConfig{}, false
}

// FileConfigPath returns the path to the user config file, delegating to
// config.DefaultPath().
func FileConfigPath() string {
	return pubconfig.DefaultPath()
}

// LoadFileConfig reads and decodes config.toml. A missing file (or an empty
// path) returns a zero config with no error; a malformed file is an error.
func LoadFileConfig(path string) (FileConfig, error) {
	res, err := pubconfig.NewStore(path).Load()
	if err != nil {
		return FileConfig{}, err
	}
	return res.Config, nil
}

// GenericBaseURLEnvVar derives the generic base-url override env var name for a
// provider: uppercased with hyphens rewritten to underscores, suffixed with
// _BASE_URL.
func GenericBaseURLEnvVar(providerName string) string {
	return pubconfig.GenericBaseURLEnvVar(providerName)
}

// SetDefaultModel persists model as the top-level `model` key in the config
// file at path, preserving comments, other keys, and table sections.
func SetDefaultModel(path, model string) error {
	return pubconfig.NewStore(path).SetDefaultModel(model)
}
