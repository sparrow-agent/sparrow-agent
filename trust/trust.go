package trust

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"sync"
)

// Decision is the tri-state trust value for a directory.
type Decision int

const (
	// Undecided means no trust decision has been recorded, or an explicit
	// undecided entry was saved.
	Undecided Decision = iota
	// Trusted means gated tools in this directory may execute without asking.
	Trusted
	// Untrusted means gated tools in this directory require explicit approval.
	Untrusted
)

// String returns the canonical lowercase label for d.
func (d Decision) String() string {
	switch d {
	case Trusted:
		return "trusted"
	case Untrusted:
		return "untrusted"
	default:
		return "undecided"
	}
}

// MarshalJSON encodes d as a JSON string ("undecided", "trusted", or "untrusted").
func (d Decision) MarshalJSON() ([]byte, error) {
	return json.Marshal(d.String())
}

// UnmarshalJSON decodes d from a JSON string ("undecided", "trusted",
// "untrusted"), boolean (true/false), or null (Undecided).
func (d *Decision) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if bytes.Equal(trimmed, []byte("null")) {
		*d = Undecided
		return nil
	}
	var b bool
	if err := json.Unmarshal(trimmed, &b); err == nil {
		if b {
			*d = Trusted
		} else {
			*d = Untrusted
		}
		return nil
	}
	var s string
	if err := json.Unmarshal(trimmed, &s); err != nil {
		return fmt.Errorf("trust: invalid decision %s", string(trimmed))
	}
	switch s {
	case "trusted":
		*d = Trusted
	case "untrusted":
		*d = Untrusted
	case "undecided", "":
		*d = Undecided
	default:
		return fmt.Errorf("trust: unknown decision %q", s)
	}
	return nil
}

// Result is the outcome of a nearest-decision lookup along the directory tree.
type Result struct {
	Decision Decision `json:"decision"`
	Path     string   `json:"path,omitempty"`
	Found    bool     `json:"found"`
}

// Entry represents one explicitly persisted directory trust record.
type Entry struct {
	Path     string   `json:"path"`
	Decision Decision `json:"decision"`
}

// Manager loads, queries, and atomically persists directory trust decisions.
// Safe for concurrent use by multiple goroutines.
type Manager struct {
	path string
	mu   sync.Mutex
	data map[string]*bool
}

// DefaultPath returns $SPARROW_HOME/trust.json, or ~/.sparrow/trust.json when
// SPARROW_HOME is unset. It returns "" if the home directory cannot be resolved.
func DefaultPath() string {
	if dir := os.Getenv("SPARROW_HOME"); dir != "" {
		return filepath.Join(dir, "trust.json")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".sparrow", "trust.json")
}

// NewManager opens (lazily creating on first write) the trust store at path.
// A missing file yields an empty Manager without error; malformed JSON returns
// an error so a corrupted store is never silently overwritten.
func NewManager(path string) (*Manager, error) {
	m := &Manager{
		path: path,
		data: make(map[string]*bool),
	}
	if path == "" {
		return m, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return m, nil
		}
		return nil, fmt.Errorf("trust: read %s: %w", path, err)
	}
	if len(raw) == 0 {
		return m, nil
	}
	if err := json.Unmarshal(raw, &m.data); err != nil {
		return nil, fmt.Errorf("trust: parse %s: %w", path, err)
	}
	if m.data == nil {
		m.data = make(map[string]*bool)
	}
	return m, nil
}

// NewMemoryManager creates a goroutine-safe in-memory Manager that performs no
// disk I/O.
func NewMemoryManager() *Manager {
	return &Manager{
		data: make(map[string]*bool),
	}
}

// NearestDecision walks up from cwd (inclusive) to the filesystem root and
// returns the nearest saved decision.
func (m *Manager) NearestDecision(cwd string) Result {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, dir := range walkUp(cwd) {
		if v, ok := m.data[dir]; ok {
			return Result{Decision: decisionFromBool(v), Path: dir, Found: true}
		}
	}
	return Result{Decision: Undecided, Found: false}
}

// DecisionFor performs an exact-path lookup (no ancestor walk).
func (m *Manager) DecisionFor(dir string) (Decision, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.data[filepath.Clean(dir)]
	if !ok {
		return Undecided, false
	}
	return decisionFromBool(v), true
}

// IsTrusted reports whether NearestDecision(cwd).Decision == Trusted.
func (m *Manager) IsTrusted(cwd string) bool {
	return m.NearestDecision(cwd).Decision == Trusted
}

// SetDecision persists dec for cleaned dir atomically via os.CreateTemp (0o600)
// and os.Rename.
func (m *Manager) SetDecision(dir string, dec Decision) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	dir = filepath.Clean(dir)
	next := maps.Clone(m.data)
	next[dir] = boolFromDecision(dec)
	return m.saveLocked(next)
}

// Forget removes any persisted entry for cleaned dir and atomically saves.
func (m *Manager) Forget(dir string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	dir = filepath.Clean(dir)
	next := maps.Clone(m.data)
	delete(next, dir)
	return m.saveLocked(next)
}

// List returns all saved entries sorted by Path in ascending order.
func (m *Manager) List() []Entry {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.data) == 0 {
		return nil
	}
	out := make([]Entry, 0, len(m.data))
	for k, v := range m.data {
		out = append(out, Entry{Path: k, Decision: decisionFromBool(v)})
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Path < out[j].Path
	})
	return out
}

func (m *Manager) saveLocked(next map[string]*bool) error {
	if m.path == "" {
		m.data = next
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(m.path), 0o700); err != nil {
		return fmt.Errorf("trust: create dir: %w", err)
	}
	b, err := json.Marshal(next)
	if err != nil {
		return fmt.Errorf("trust: marshal: %w", err)
	}
	b = append(b, '\n')
	dir := filepath.Dir(m.path)
	f, err := os.CreateTemp(dir, filepath.Base(m.path)+".*.tmp")
	if err != nil {
		return fmt.Errorf("trust: create temp file: %w", err)
	}
	tmpPath := f.Name()
	cleanup := func() { _ = os.Remove(tmpPath) }
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		cleanup()
		return fmt.Errorf("trust: write %s: %w", tmpPath, err)
	}
	if err := f.Close(); err != nil {
		cleanup()
		return fmt.Errorf("trust: close %s: %w", tmpPath, err)
	}
	if err := os.Rename(tmpPath, m.path); err != nil {
		cleanup()
		return fmt.Errorf("trust: rename %s: %w", m.path, err)
	}
	m.data = next
	return nil
}

func decisionFromBool(b *bool) Decision {
	if b == nil {
		return Undecided
	}
	if *b {
		return Trusted
	}
	return Untrusted
}

func boolFromDecision(d Decision) *bool {
	switch d {
	case Trusted:
		v := true
		return &v
	case Untrusted:
		v := false
		return &v
	default:
		return nil
	}
}

func walkUp(cwd string) []string {
	cwd = filepath.Clean(cwd)
	if cwd == "" || cwd == "." {
		return nil
	}
	var dirs []string
	cur := cwd
	for {
		dirs = append(dirs, cur)
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return dirs
}
