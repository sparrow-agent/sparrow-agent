// Package config implements sparrow's optional user config file at
// ~/.config/sparrow/config.toml (honoring $XDG_CONFIG_HOME when set) plus the
// provider-agnostic base-url env-var name derivation. Values in the file
// replace sparrow's built-in defaults, but an explicit command-line flag always
// wins over the file:
//
//	command-line flag > config.toml > built-in default
//
// A missing file is not an error (defaults apply); a malformed file is surfaced
// to the caller so it can warn rather than silently ignore user intent.
//
// The package is intentionally free of any cliOptions/run-assembly concern: it
// only loads and decodes the file and derives env-var names. Overlaying a
// FileConfig onto the parsed CLI options lives in cmd/sparrow, alongside the
// options struct it mutates.
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/BurntSushi/toml"
)

// FileConfig is the on-disk shape of config.toml. Every field is optional; an
// absent (zero-value) field leaves the corresponding default/flag untouched.
// Keys are snake_case to read naturally in TOML.
type FileConfig struct {
	Model   string `toml:"model"`
	BaseURL string `toml:"base_url"`
	APIKey  string `toml:"api_key"`
	// Credential is a named credential REFERENCE (issue #568): the literal key
	// lives in $SPARROW_HOME/.credentials.yaml (mode 0600) under this name, and
	// config.toml carries only the name. It resolves to the API-key tier, below
	// an explicit --api-key flag. Empty means no reference.
	Credential    string      `toml:"credential"`
	Protocol      string      `toml:"protocol"`
	Provider      string      `toml:"provider"`
	ThinkingLevel string      `toml:"thinking_level"`
	OutputFormat  string      `toml:"output_format"`
	ContextWindow IntOrString `toml:"context_window"`
	NoTools       bool        `toml:"no_tools"`
	NoSkills      bool        `toml:"no_skills"`
	Approve       bool        `toml:"approve"`
	SystemPrompt  string      `toml:"system_prompt"`
	// AllowedTools and DisallowedTools are the tool-level admission boundary:
	// the config-file tier of --allowed-tools / --disallowed-tools. Names match
	// case-insensitively and DisallowedTools wins when a name appears in both.
	// A CLI flag replaces the file value wholesale rather than merging with it,
	// so passing --allowed-tools can widen a boundary the file narrowed.
	AllowedTools    []string `toml:"allowed_tools"`
	DisallowedTools []string `toml:"disallowed_tools"`
	// Prompts is the config.toml `prompts` array: paths (files or dirs) to load
	// prompt templates from at the settings tier (mirrors pi's settings prompts).
	Prompts []string `toml:"prompts"`
	// Memory, Checkpoint, and Compaction are nested TOML tables for the
	// persistent-memory / infinite-context feature. They are pure config
	// plumbing here; defaults/parsing live in memory.go (Resolve* helpers) and
	// the overlay into runtime options lives in cmd/sparrow. See
	// tasks/spec-persistent-memory-infinite-context.md §3/§4/§5.2.
	Memory     MemoryConfig     `toml:"memory"`
	Checkpoint CheckpointConfig `toml:"checkpoint"`
	Compaction CompactionConfig `toml:"compaction"`
	// Dream is the [dream] TOML table for the /dream memory-consolidation
	// feature. Pure config plumbing here; defaults/normalization live in
	// internal/dream (Config). See tasks/spec-dream-memory-consolidation.md
	// §3.3.
	Dream DreamConfig `toml:"dream"`
	// Models is the config.toml `[[models]]` array of tables declaring a user's
	// curated model list for `/model` selection and custom gateway routing.
	Models []ModelConfig `toml:"models"`
}

// ModelConfig is one `[[models]]` entry in config.toml. ID is required; empty
// optional fields fall back to top-level config values or the resolved
// provider's built-in defaults.
type ModelConfig struct {
	ID            string      `toml:"id"`
	Label         string      `toml:"label"`
	Provider      string      `toml:"provider"`
	BaseURL       string      `toml:"base_url"`
	Protocol      string      `toml:"protocol"`
	Credential    string      `toml:"credential"`
	ThinkingLevel string      `toml:"thinking_level"`
	ContextWindow IntOrString `toml:"context_window"`
}

// ParseThinkingLevel validates a configured reasoning-effort level
// (off|minimal|low|medium|high|xhigh|max). Empty/whitespace input returns
// ("", nil) so callers can treat an absent field as "use default".
func ParseThinkingLevel(s string) (string, error) {
	v := strings.TrimSpace(s)
	if v == "" {
		return "", nil
	}
	switch v {
	case "off", "minimal", "low", "medium", "high", "xhigh", "max":
		return v, nil
	default:
		return "", fmt.Errorf("thinking_level: invalid level %q (want off|minimal|low|medium|high|xhigh|max)", v)
	}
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
		out = append(out, ModelConfig{
			ID:            id,
			Label:         strings.TrimSpace(m.Label),
			Provider:      strings.TrimSpace(m.Provider),
			BaseURL:       strings.TrimSpace(m.BaseURL),
			Protocol:      strings.TrimSpace(m.Protocol),
			Credential:    strings.TrimSpace(m.Credential),
			ThinkingLevel: strings.TrimSpace(m.ThinkingLevel),
			ContextWindow: cw,
		})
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

// DreamConfig is the [dream] TOML table for /dream memory consolidation.
// Enabled is a pointer so an absent key (nil) is distinguishable from an
// explicit false: nil is treated as true, only enabled = false disables
// auto-trigger. IntervalDays and RecentSessions use zero as "apply default"
// (7 and 20 respectively); normalization lives in dream.Config.
type DreamConfig struct {
	Enabled        *bool `toml:"enabled"`
	IntervalDays   int   `toml:"interval_days"`
	RecentSessions int   `toml:"recent_sessions"`
}

// FileConfigPath returns the path to the user config file:
// $XDG_CONFIG_HOME/sparrow/config.toml, or ~/.config/sparrow/config.toml by default.
// It returns "" when neither can be resolved, so the caller treats the file as
// absent.
func FileConfigPath() string {
	if dir := os.Getenv("XDG_CONFIG_HOME"); dir != "" {
		return filepath.Join(dir, "sparrow", "config.toml")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".config", "sparrow", "config.toml")
}

// LoadFileConfig reads and decodes config.toml. A missing file (or an empty
// path) returns a zero config with no error; a malformed file is an error.
func LoadFileConfig(path string) (FileConfig, error) {
	if path == "" {
		return FileConfig{}, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return FileConfig{}, nil
		}
		return FileConfig{}, fmt.Errorf("read config %s: %w", path, err)
	}
	var cfg FileConfig
	if err := toml.Unmarshal(data, &cfg); err != nil {
		return FileConfig{}, fmt.Errorf("parse config %s: %w", path, err)
	}
	return cfg, nil
}

// GenericBaseURLEnvVar derives the generic base-url override env var name for a
// provider: the provider name uppercased with hyphens rewritten to underscores,
// suffixed with _BASE_URL. For example "zai-coding-cn" → "ZAI_CODING_CN_BASE_URL"
// and "deepseek" → "DEEPSEEK_BASE_URL". An empty provider name yields "".
//
// It lives here (not with ResolveBaseURL) because it is a pure name derivation
// with no dependency on the provider registry — the provider-agnostic part of
// base-url resolution. ResolveBaseURL itself lives in internal/provider.
func GenericBaseURLEnvVar(providerName string) string {
	n := strings.TrimSpace(providerName)
	if n == "" {
		return ""
	}
	n = strings.ReplaceAll(n, "-", "_")
	return strings.ToUpper(n) + "_BASE_URL"
}

// DefaultModelID returns the startup default model id implied by the config:
// the explicit top-level `model` value when set, otherwise the first
// normalized [[models]] entry (matching applyFileConfig's fallback). It returns
// "" when the config declares neither.
func (c FileConfig) DefaultModelID() string {
	if m := strings.TrimSpace(c.Model); m != "" {
		return m
	}
	if models := NormalizeModels(c.Models); len(models) > 0 {
		return models[0].ID
	}
	return ""
}

// SetDefaultModel persists model as the top-level `model` key in the config
// file at path, preserving the rest of the file (comments, other keys, and
// [[models]]/table sections). A missing file and parent directory are created.
// The edited document is re-parsed before the atomic write so a malformed
// result is never committed.
func SetDefaultModel(path, model string) error {
	model = strings.TrimSpace(model)
	if model == "" {
		return fmt.Errorf("default model: empty model id")
	}
	if strings.TrimSpace(path) == "" {
		return fmt.Errorf("default model: config path unavailable")
	}
	data, err := os.ReadFile(path)
	existed := true
	if err != nil {
		if !os.IsNotExist(err) {
			return fmt.Errorf("read config %s: %w", path, err)
		}
		existed = false
		data = nil
	}
	mode := os.FileMode(0o644)
	if existed {
		if info, statErr := os.Stat(path); statErr == nil {
			mode = info.Mode().Perm()
		}
		var cfg FileConfig
		if err := toml.Unmarshal(data, &cfg); err != nil {
			return fmt.Errorf("parse config %s: %w", path, err)
		}
	}
	updated := setTOMLTopLevelString(string(data), "model", model)
	var check FileConfig
	if err := toml.Unmarshal([]byte(updated), &check); err != nil {
		return fmt.Errorf("update config %s: %w", path, err)
	}
	if check.Model != model {
		return fmt.Errorf("update config %s: model key was not applied", path)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create config dir %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".config-*.toml")
	if err != nil {
		return fmt.Errorf("write config %s: %w", path, err)
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpName) }
	if _, err := tmp.WriteString(updated); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("write config %s: %w", path, err)
	}
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("write config %s: %w", path, err)
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return fmt.Errorf("write config %s: %w", path, err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		cleanup()
		return fmt.Errorf("write config %s: %w", path, err)
	}
	return nil
}

// setTOMLTopLevelString replaces the top-level key assignment in content, or
// inserts one ahead of the first table header, without re-encoding the rest of
// the document. Line endings are preserved.
func setTOMLTopLevelString(content, key, value string) string {
	newline := "\n"
	if strings.Contains(content, "\r\n") {
		newline = "\r\n"
	}
	encoded := key + " = " + tomlBasicString(value)

	var lines []string
	start := 0
	for i := 0; i < len(content); i++ {
		if content[i] == '\n' {
			lines = append(lines, content[start:i+1])
			start = i + 1
		}
	}
	if start < len(content) {
		lines = append(lines, content[start:])
	}

	insertAt := -1
	inMultiBasic, inMultiLit := false, false
	arrayDepth := 0
	for i, raw := range lines {
		line := strings.TrimRight(raw, "\r\n")
		if inMultiBasic || inMultiLit || arrayDepth > 0 {
			inMultiBasic, inMultiLit, arrayDepth = advanceTOMLState(line, inMultiBasic, inMultiLit, arrayDepth)
			continue
		}
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "[") {
			insertAt = i
			break
		}
		if lineDefinesTOMLKey(line, key) {
			ending := raw[len(line):]
			if ending == "" {
				ending = newline
			}
			lines[i] = encoded + ending
			return strings.Join(lines, "")
		}
		inMultiBasic, inMultiLit, arrayDepth = advanceTOMLState(line, false, false, 0)
	}
	if insertAt < 0 {
		insertAt = len(lines)
		if insertAt > 0 && !strings.HasSuffix(lines[insertAt-1], "\n") {
			lines[insertAt-1] += newline
		}
	}
	lines = append(lines[:insertAt], append([]string{encoded + newline}, lines[insertAt:]...)...)
	return strings.Join(lines, "")
}

func advanceTOMLState(line string, inBasic, inLit bool, depth int) (bool, bool, int) {
	for j := 0; j < len(line); {
		switch {
		case inBasic:
			if line[j] == '\\' {
				j += 2
				continue
			}
			if strings.HasPrefix(line[j:], `"""`) && (j+3 >= len(line) || line[j+3] != '"') {
				inBasic = false
				j += 3
				continue
			}
			j++
		case inLit:
			if strings.HasPrefix(line[j:], "'''") && (j+3 >= len(line) || line[j+3] != '\'') {
				inLit = false
				j += 3
				continue
			}
			j++
		default:
			switch {
			case line[j] == '#':
				return false, false, depth
			case strings.HasPrefix(line[j:], `"""`):
				inBasic = true
				j += 3
			case strings.HasPrefix(line[j:], "'''"):
				inLit = true
				j += 3
			case line[j] == '"':
				j++
				for j < len(line) {
					if line[j] == '\\' {
						j += 2
						continue
					}
					if line[j] == '"' {
						j++
						break
					}
					j++
				}
			case line[j] == '\'':
				j++
				for j < len(line) {
					if line[j] == '\'' {
						j++
						break
					}
					j++
				}
			case line[j] == '[':
				depth++
				j++
			case line[j] == ']':
				if depth > 0 {
					depth--
				}
				j++
			default:
				j++
			}
		}
	}
	return inBasic, inLit, depth
}

func lineDefinesTOMLKey(line, key string) bool {
	trimmed := strings.TrimLeft(line, " \t")
	if trimmed == "" || strings.HasPrefix(trimmed, "#") {
		return false
	}
	var rest string
	switch {
	case strings.HasPrefix(trimmed, `"`+key+`"`):
		rest = trimmed[len(key)+2:]
	case strings.HasPrefix(trimmed, "'"+key+"'"):
		rest = trimmed[len(key)+2:]
	case strings.HasPrefix(trimmed, key):
		rest = trimmed[len(key):]
	default:
		return false
	}
	rest = strings.TrimLeft(rest, " \t")
	return strings.HasPrefix(rest, "=")
}

// tomlBasicString quotes s as a TOML basic string ("...").
func tomlBasicString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\b':
			b.WriteString(`\b`)
		case '\t':
			b.WriteString(`\t`)
		case '\n':
			b.WriteString(`\n`)
		case '\f':
			b.WriteString(`\f`)
		case '\r':
			b.WriteString(`\r`)
		default:
			if r < 0x20 || r == 0x7f {
				fmt.Fprintf(&b, `\u%04X`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}
