// Package trust persists per-directory trust decisions so sparrow can avoid running
// side-effect tools (bash/write/edit) in directories the user has not trusted
// (US-018, #134). Disk storage and ancestor lookups are delegated to the public
// github.com/sparrow-agent/sparrow-agent/trust package; this internal wrapper
// preserves the CLI-only process-wide session trust map ("just once" / "always").
package trust

import (
	"path/filepath"
	"sync"

	pubtrust "github.com/sparrow-agent/sparrow-agent/trust"
)

// Decision is the tri-state trust value for a directory.
type Decision = pubtrust.Decision

const (
	// Undecided means no decision is saved for the directory (or an explicit
	// null entry). The caller should prompt the user and treat side-effect
	// tools as requiring confirmation.
	Undecided = pubtrust.Undecided
	// Trusted means side-effect tools may run without confirmation.
	Trusted = pubtrust.Trusted
	// Untrusted means side-effect tools require confirmation.
	Untrusted = pubtrust.Untrusted
)

// Result is the outcome of a nearest-decision lookup.
type Result = pubtrust.Result

// Manager loads and persists trust decisions to a JSON file (path -> *bool) via
// the public trust.Manager, and additionally tracks process-local session
// grants for the interactive CLI/REPL.
type Manager struct {
	path  string
	store *pubtrust.Manager
	mu    sync.Mutex
	// session marks directories trusted for the current CLI process only ("just
	// once"). It is never persisted and is consulted by IsTrusted before the
	// on-disk data, so a one-shot grant takes effect immediately.
	session map[string]bool
}

// DefaultPath returns the trust file location: $SPARROW_HOME/trust.json, or
// ~/.sparrow/trust.json when SPARROW_HOME is unset.
func DefaultPath() string {
	return pubtrust.DefaultPath()
}

// NewManager loads the trust file at path. A missing file is not an error;
// malformed JSON returns an error.
func NewManager(path string) (*Manager, error) {
	store, err := pubtrust.NewManager(path)
	if err != nil {
		return nil, err
	}
	return &Manager{
		path:    path,
		store:   store,
		session: make(map[string]bool),
	}, nil
}

// walkUp returns the directory chain from cwd (inclusive) up to the filesystem
// root, in nearest-first order. Paths are cleaned. An empty cwd yields no
// entries.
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

// NearestTrustDecision walks up from cwd (inclusive) to the filesystem root and
// returns the nearest saved decision.
func (m *Manager) NearestTrustDecision(cwd string) Result {
	return m.store.NearestDecision(cwd)
}

// IsTrusted reports whether cwd is trusted for side-effect execution. It
// returns true when cwd (or an ancestor) was granted CLI session trust via
// SetSessionTrust, or when the nearest persisted decision is Trusted.
func (m *Manager) IsTrusted(cwd string) bool {
	m.mu.Lock()
	for _, dir := range walkUp(cwd) {
		if m.session[dir] {
			m.mu.Unlock()
			return true
		}
	}
	m.mu.Unlock()
	return m.store.IsTrusted(cwd)
}

// SetDecision persists a decision for dir.
func (m *Manager) SetDecision(dir string, dec Decision) error {
	return m.store.SetDecision(dir, dec)
}

// SetSessionTrust grants trust for dir for the current CLI process only.
func (m *Manager) SetSessionTrust(dir string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.session[filepath.Clean(dir)] = true
}

// ClearSessionTrust revokes any session trust granted for dir or an ancestor.
func (m *Manager) ClearSessionTrust(dir string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, d := range walkUp(dir) {
		delete(m.session, d)
	}
}

// Forget removes any saved decision for dir.
func (m *Manager) Forget(dir string) error {
	return m.store.Forget(dir)
}

// DecisionFor performs an exact-path lookup (no ancestor walk).
func (m *Manager) DecisionFor(dir string) (Decision, bool) {
	return m.store.DecisionFor(dir)
}
