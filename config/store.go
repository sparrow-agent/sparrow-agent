package config

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/BurntSushi/toml"
)

// DefaultPath returns the user config.toml path:
//  1. If SPARROW_HOME is set and $SPARROW_HOME/config.toml exists (non-dir),
//     returns $SPARROW_HOME/config.toml;
//  2. Otherwise returns $XDG_CONFIG_HOME/sparrow/config.toml (falling back to
//     ~/.config/sparrow/config.toml when XDG_CONFIG_HOME is unset).
//
// Returns "" when neither can be resolved.
func DefaultPath() string {
	if dir := strings.TrimSpace(os.Getenv("SPARROW_HOME")); dir != "" {
		candidate := filepath.Join(dir, "config.toml")
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate
		}
	}
	if dir := os.Getenv("XDG_CONFIG_HOME"); dir != "" {
		return filepath.Join(dir, "sparrow", "config.toml")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".config", "sparrow", "config.toml")
}

// Store provides goroutine-safe, atomic read/write access to config.toml or an
// in-memory Config.
type Store struct {
	mu     sync.Mutex
	path   string
	mem    bool
	memCfg Config
}

// NewStore creates a file-backed Store strictly reading and writing path. It
// does not probe SPARROW_HOME or XDG_CONFIG_HOME.
func NewStore(path string) *Store {
	return &Store{path: path}
}

// NewMemoryStore creates an in-memory Store seeded with a deep copy of initial.
func NewMemoryStore(initial Config) *Store {
	return &Store{
		mem:    true,
		memCfg: cloneConfig(initial),
	}
}

// Path returns the configured file path ("" for memory stores).
func (s *Store) Path() string {
	return s.path
}

// Load reads config.toml and returns both the parsed Config and diagnostics
// (including unknown/undecoded TOML keys with spell-check suggestions). A
// missing file or empty path returns a zero Config with nil diagnostics and nil
// error.
func (s *Store) Load() (LoadResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loadLocked()
}

func (s *Store) loadLocked() (LoadResult, error) {
	if s.mem {
		cfg := cloneConfig(s.memCfg)
		return LoadResult{
			Config:      cfg,
			Diagnostics: Validate(cfg),
		}, nil
	}
	if s.path == "" {
		return LoadResult{}, nil
	}
	data, err := os.ReadFile(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			return LoadResult{Path: s.path}, nil
		}
		return LoadResult{}, fmt.Errorf("read config %s: %w", s.path, err)
	}
	var cfg Config
	md, err := toml.Decode(string(data), &cfg)
	if err != nil {
		return LoadResult{}, fmt.Errorf("parse config %s: %w", s.path, err)
	}
	diags := unknownKeyDiagnostics(md.Undecoded())
	diags = append(diags, Validate(cfg)...)
	return LoadResult{
		Config:      cfg,
		Diagnostics: diags,
		Path:        s.path,
	}, nil
}

// Save validates cfg and atomically writes config.toml via os.CreateTemp (same
// directory) + os.Rename. Save performs full TOML serialization and does not
// preserve hand-written comments. When cfg.APIKey is non-empty, the file mode
// is forced to 0o600; otherwise the existing mode (or 0o644) is kept. Any
// SeverityError diagnostic rejects the write before touching disk or memory.
func (s *Store) Save(cfg Config) ([]Diagnostic, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saveLocked(cfg)
}

func (s *Store) saveLocked(cfg Config) ([]Diagnostic, error) {
	diags := Validate(cfg)
	if errDiag, hasErr := hasErrorDiagnostic(diags); hasErr {
		return diags, fmt.Errorf("config validation failed: %s: %s", errDiag.Field, errDiag.Message)
	}
	if s.mem {
		s.memCfg = cloneConfig(cfg)
		return diags, nil
	}
	if strings.TrimSpace(s.path) == "" {
		return diags, fmt.Errorf("save config: config path unavailable")
	}
	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(cfg); err != nil {
		return diags, fmt.Errorf("encode config %s: %w", s.path, err)
	}
	mode := os.FileMode(0o644)
	if info, err := os.Stat(s.path); err == nil {
		mode = info.Mode().Perm()
	}
	if strings.TrimSpace(cfg.APIKey) != "" {
		mode = 0o600
	}
	if err := writeFileAtomic(s.path, buf.Bytes(), mode); err != nil {
		return diags, fmt.Errorf("write config %s: %w", s.path, err)
	}
	return diags, nil
}

// A qualified picker choice also selects its connection. Update both keys
// atomically so a previous default cannot silently redirect the next launch.
func defaultConnection(cfg Config, model string) string {
	if name, _, ok := strings.Cut(model, ":"); ok {
		if _, known := cfg.Connections[name]; known {
			return name
		}
	}
	for _, entry := range cfg.Models {
		if entry.ID == model && entry.Connection == "" {
			return ""
		}
	}
	return cfg.Connection
}

// SetDefaultModel performs a comment-preserving surgical update of the
// default model and connection, leaving comments, formatting, and unknown keys intact.
// A missing file and parent directory are created.
func (s *Store) SetDefaultModel(model string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	model = strings.TrimSpace(model)
	if model == "" {
		return fmt.Errorf("default model: empty model id")
	}
	if s.mem {
		s.memCfg.Connection = defaultConnection(s.memCfg, model)
		s.memCfg.Model = model
		return nil
	}
	if strings.TrimSpace(s.path) == "" {
		return fmt.Errorf("default model: config path unavailable")
	}
	data, err := os.ReadFile(s.path)
	existed := true
	if err != nil {
		if !os.IsNotExist(err) {
			return fmt.Errorf("read config %s: %w", s.path, err)
		}
		existed = false
		data = nil
	}
	mode := os.FileMode(0o644)
	var cfg Config
	if existed {
		if info, statErr := os.Stat(s.path); statErr == nil {
			mode = info.Mode().Perm()
		}
		if err := toml.Unmarshal(data, &cfg); err != nil {
			return fmt.Errorf("parse config %s: %w", s.path, err)
		}
	}
	updated := setTOMLTopLevelString(string(data), "model", model)
	connection := defaultConnection(cfg, model)
	if cfg.Connection != connection {
		updated = setTOMLTopLevelString(updated, "connection", connection)
	}
	var check Config
	if err := toml.Unmarshal([]byte(updated), &check); err != nil {
		return fmt.Errorf("update config %s: %w", s.path, err)
	}
	if check.Model != model || check.Connection != connection {
		return fmt.Errorf("update config %s: model key was not applied", s.path)
	}
	if err := writeFileAtomic(s.path, []byte(updated), mode); err != nil {
		return fmt.Errorf("write config %s: %w", s.path, err)
	}
	return nil
}

// Update atomically loads, applies fn, validates, and saves under Store mutex.
func (s *Store) Update(fn func(*Config) error) ([]Diagnostic, error) {
	if fn == nil {
		return nil, fmt.Errorf("config update: nil updater function")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	res, err := s.loadLocked()
	if err != nil {
		return nil, err
	}
	cfg := res.Config
	if err := fn(&cfg); err != nil {
		return res.Diagnostics, err
	}
	return s.saveLocked(cfg)
}

func writeFileAtomic(path string, content []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".config-*.toml")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpName) }
	if _, err := tmp.Write(content); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		cleanup()
		return err
	}
	return nil
}

var knownTopLevelKeys = []string{
	"model", "base_url", "api_key", "credential", "protocol", "provider",
	"thinking_level", "output_format", "context_window", "no_tools", "no_skills",
	"approve", "system_prompt", "allowed_tools", "disallowed_tools", "prompts",
	"predict_prompt", "predict_prompt_history", "status_line", "inline_scroll",
	"disabled_plugins", "connection", "connections", "models", "memory", "checkpoint", "compaction", "dream",
}

var knownSectionKeys = map[string][]string{
	"models": {
		"id", "connection", "max_output_tokens", "service_tier", "label", "badge", "tags", "rank", "provider", "base_url",
		"protocol", "credential", "thinking_level", "context_window",
		"sampling_params_by_thinking_level", "compaction", "image_limits",
	},
	"models.compaction": {
		"max_context", "reserved",
	},
	"models.image_limits": {
		"max_width_px", "max_height_px", "max_bytes",
	},
	"memory": {
		"enabled", "reconcile_on_search", "search_score_floor", "cc_index",
	},
	"checkpoint": {
		"thresholds", "reserved", "push_caps",
	},
	"compaction": {
		"max_context",
	},
	"dream": {
		"enabled", "interval_days", "recent_sessions", "model",
	},
	"status_line": {
		"type", "command", "refresh_ms", "timeout_ms", "mirror_transcript",
	},
}

func unknownKeyDiagnostics(undecoded []toml.Key) []Diagnostic {
	if len(undecoded) == 0 {
		return nil
	}
	diags := make([]Diagnostic, 0, len(undecoded))
	for _, k := range undecoded {
		field := k.String()
		candidates := candidatesForKey(k)
		leaf := k[len(k)-1]
		msg := fmt.Sprintf("unknown config key %q", field)
		if suggestion := closestMatch(leaf, candidates, 2); suggestion != "" {
			msg = fmt.Sprintf("unknown config key %q (did you mean %q?)", field, suggestion)
		}
		diags = append(diags, Diagnostic{
			Severity: SeverityWarning,
			Field:    field,
			Message:  msg,
		})
	}
	return diags
}

func candidatesForKey(k toml.Key) []string {
	if len(k) == 1 {
		return knownTopLevelKeys
	}
	parent := strings.Join(k[:len(k)-1], ".")
	if k[0] == "connections" && len(k) == 3 {
		return []string{"provider", "model", "base_url", "credential", "protocol"}
	}
	if c, ok := knownSectionKeys[parent]; ok {
		return c
	}
	if k[0] == "models" && len(k) >= 3 && k[1] == "sampling_params_by_thinking_level" {
		if len(k) == 3 {
			return []string{"off", "minimal", "low", "medium", "high", "xhigh", "max"}
		}
		return []string{"temperature", "top_p"}
	}
	return nil
}

func closestMatch(target string, candidates []string, maxDist int) string {
	target = strings.ToLower(target)
	best := ""
	bestDist := maxDist + 1
	for _, c := range candidates {
		d := levenshtein(target, strings.ToLower(c))
		if d > 0 && d < bestDist {
			bestDist = d
			best = c
		}
	}
	return best
}

func levenshtein(a, b string) int {
	ra := []rune(a)
	rb := []rune(b)
	if len(ra) == 0 {
		return len(rb)
	}
	if len(rb) == 0 {
		return len(ra)
	}
	prev := make([]int, len(rb)+1)
	curr := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		curr[0] = i
		for j := 1; j <= len(rb); j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			del := prev[j] + 1
			ins := curr[j-1] + 1
			sub := prev[j-1] + cost
			m := del
			if ins < m {
				m = ins
			}
			if sub < m {
				m = sub
			}
			curr[j] = m
		}
		prev, curr = curr, prev
	}
	return prev[len(rb)]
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
			inMultiBasic, inMultiLit, arrayDepth, _ = advanceTOMLState(line, inMultiBasic, inMultiLit, arrayDepth)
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
			if _, _, _, comment := advanceTOMLState(line, false, false, 0); comment >= 0 {
				encoded += " " + line[comment:]
			}
			lines[i] = encoded + ending
			return strings.Join(lines, "")
		}
		inMultiBasic, inMultiLit, arrayDepth, _ = advanceTOMLState(line, false, false, 0)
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

// The last return value locates an unquoted inline comment, or -1.
func advanceTOMLState(line string, inBasic, inLit bool, depth int) (bool, bool, int, int) {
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
				return false, false, depth, j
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
	return inBasic, inLit, depth, -1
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
