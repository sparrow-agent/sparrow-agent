// Package subagentstatus publishes per-process, per-session snapshots of active
// and recently finished sub-agents under $SPARROW_HOME/subagents (default
// ~/.sparrow/subagents) for external consumers such as `sparrow subagents`.
package subagentstatus

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	SnapshotVersion = 1
	MaxSubagents    = 24
	maxTaskRunes    = 120
)

const (
	StateRunning = "running"
	StateDone    = "done"
	StateFailed  = "failed"
)

// Subagent is one dispatched sub-agent record. Field names match the external
// sub-agent timeline JSON contract.
type Subagent struct {
	ID     string `json:"id"`
	Type   string `json:"type,omitempty"`
	Task   string `json:"task,omitempty"`
	Model  string `json:"model,omitempty"`
	Tool   string `json:"tool,omitempty"`
	Turn   string `json:"turn,omitempty"`
	Path   string `json:"path,omitempty"`
	Start  int64  `json:"start"`
	End    int64  `json:"end,omitempty"`
	State  string `json:"state"`
	Tokens int    `json:"tokens,omitempty"`
}

// Snapshot is the persisted state of one process/session's sub-agents.
type Snapshot struct {
	Version   int        `json:"version"`
	PID       int        `json:"pid"`
	Pane      string     `json:"pane,omitempty"`
	Session   string     `json:"session,omitempty"`
	Dir       string     `json:"dir,omitempty"`
	Updated   int64      `json:"updated"`
	Subagents []Subagent `json:"subagents"`
}

// Options configures a Tracker. Zero values fall back to environment and
// current-process defaults.
type Options struct {
	Path    string
	Pane    string
	Session string
	Dir     string
	PID     int
	Now     func() time.Time
}

// Tracker records sub-agent lifecycle events and writes them atomically. All
// methods are safe for concurrent use. A closed Tracker never writes again.
type Tracker struct {
	mu      sync.Mutex
	path    string
	pane    string
	session string
	dir     string
	pid     int
	now     func() time.Time
	subs    map[string]*Subagent
	closed  bool
}

type trackerKey struct{}

// TrackerFromContext returns the tracker attached to ctx, or nil.
func TrackerFromContext(ctx context.Context) *Tracker {
	if ctx == nil {
		return nil
	}
	t, _ := ctx.Value(trackerKey{}).(*Tracker)
	return t
}

// WithTracker attaches tracker to ctx for tool execution.
func WithTracker(ctx context.Context, tracker *Tracker) context.Context {
	if tracker == nil {
		return ctx
	}
	return context.WithValue(ctx, trackerKey{}, tracker)
}

// HomeDir returns $SPARROW_HOME or ~/.sparrow when unset.
func HomeDir() string {
	if dir := strings.TrimSpace(os.Getenv("SPARROW_HOME")); dir != "" {
		return dir
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".sparrow")
}

// Dir returns the directory holding sub-agent snapshot files.
func Dir() string {
	home := HomeDir()
	if home == "" {
		return ""
	}
	return filepath.Join(home, "subagents")
}

func paneEnv() string {
	if p := strings.TrimSpace(os.Getenv("SPARROW_PANE")); p != "" {
		return p
	}
	return strings.TrimSpace(os.Getenv("HYLA_PANE"))
}

// New creates a tracker for the current process/session. The snapshot file is
// written lazily on the first sub-agent event and removed by Close.
func New(sessionID, dir string) *Tracker {
	return NewWithOptions(Options{Pane: paneEnv(), Session: sessionID, Dir: dir})
}

func snapshotPath(dir, session string, pid int) string {
	return filepath.Join(dir, fmt.Sprintf("pid-%d-%s.json", pid, safeSegment(session)))
}

func safeSegment(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "default"
	}
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		}
		if b.Len() >= 24 {
			break
		}
	}
	if b.Len() == 0 {
		return "default"
	}
	return b.String()
}

// NewWithOptions builds a Tracker with explicit identity fields.
func NewWithOptions(opts Options) *Tracker {
	pid := opts.PID
	if pid == 0 {
		pid = os.Getpid()
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	t := &Tracker{
		pane:    strings.TrimSpace(opts.Pane),
		session: opts.Session,
		dir:     opts.Dir,
		pid:     pid,
		now:     now,
		subs:    make(map[string]*Subagent),
	}
	if opts.Path != "" {
		t.path = opts.Path
	} else if dir := Dir(); dir != "" {
		t.path = snapshotPath(dir, t.session, t.pid)
	}
	return t
}

// Path returns the current snapshot file path ("" when unresolvable or closed).
func (t *Tracker) Path() string {
	if t == nil {
		return ""
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.path
}

// Session returns the session id currently recorded by the tracker.
func (t *Tracker) Session() string {
	if t == nil {
		return ""
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.session
}

// Rebind switches drivers to a fresh tracker for sessionID, closing the old
// tracker first (which removes its file and blocks late writes from any still
// finishing sub-agents of the previous session). When the session did not
// change, the existing tracker is returned unchanged.
func Rebind(tr *Tracker, sessionID, dir string) *Tracker {
	if tr != nil && tr.Session() == sessionID {
		return tr
	}
	if tr != nil {
		tr.Close()
	}
	return New(sessionID, dir)
}

// Start records a newly dispatched sub-agent as running.
func (t *Tracker) Start(id, typ, task string) {
	if t == nil || id == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return
	}
	t.subs[id] = &Subagent{
		ID:    id,
		Type:  typ,
		Task:  oneLine(task, maxTaskRunes),
		Tool:  "Starting",
		Start: t.now().UnixMilli(),
		State: StateRunning,
	}
	t.pruneLocked()
	t.writeLocked()
}

// SetModel records the model running a sub-agent when set or changed.
func (t *Tracker) SetModel(id, model string) {
	if t == nil || id == "" || model == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return
	}
	if s, ok := t.subs[id]; ok && s.Model != model {
		s.Model = model
		t.writeLocked()
	}
}

// Update refreshes a running sub-agent's activity and output token count.
func (t *Tracker) Update(id, activity string, tokens int) {
	if t == nil || id == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return
	}
	s, ok := t.subs[id]
	if !ok {
		s = &Subagent{ID: id, Start: t.now().UnixMilli(), State: StateRunning}
		t.subs[id] = s
	}
	changed := false
	if activity != "" {
		if act := oneLine(activity, maxTaskRunes); s.Tool != act {
			s.Tool = act
			changed = true
		}
	}
	if s.Tokens != tokens {
		s.Tokens = tokens
		changed = true
	}
	if changed {
		t.pruneLocked()
		t.writeLocked()
	}
}

// Finish marks a sub-agent done or failed and clears its current activity.
func (t *Tracker) Finish(id string, failed bool) {
	if t == nil || id == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return
	}
	if s, ok := t.subs[id]; ok {
		if failed {
			s.State = StateFailed
		} else {
			s.State = StateDone
		}
		s.End = t.now().UnixMilli()
		s.Tool = ""
		t.writeLocked()
	}
}

// Snapshot returns a sorted copy of the current state.
func (t *Tracker) Snapshot() Snapshot {
	if t == nil {
		return Snapshot{Version: SnapshotVersion}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.snapshotLocked()
}

func (t *Tracker) snapshotLocked() Snapshot {
	snap := Snapshot{
		Version:   SnapshotVersion,
		PID:       t.pid,
		Pane:      t.pane,
		Session:   t.session,
		Dir:       t.dir,
		Updated:   t.now().UnixMilli(),
		Subagents: make([]Subagent, 0, len(t.subs)),
	}
	for _, s := range t.subs {
		snap.Subagents = append(snap.Subagents, *s)
	}
	sort.SliceStable(snap.Subagents, func(i, j int) bool {
		a, b := snap.Subagents[i], snap.Subagents[j]
		if (a.State == StateRunning) != (b.State == StateRunning) {
			return a.State == StateRunning
		}
		if a.Start != b.Start {
			return a.Start > b.Start
		}
		return a.ID < b.ID
	})
	return snap
}

func (t *Tracker) pruneLocked() {
	for len(t.subs) > MaxSubagents {
		var oldestID string
		var oldestEnd int64
		for id, s := range t.subs {
			if s.State == StateRunning {
				continue
			}
			if oldestID == "" || s.End < oldestEnd || (s.End == oldestEnd && id < oldestID) {
				oldestID, oldestEnd = id, s.End
			}
		}
		if oldestID == "" {
			return
		}
		delete(t.subs, oldestID)
	}
}

func (t *Tracker) writeLocked() {
	if t.path == "" || t.closed {
		return
	}
	data, err := json.MarshalIndent(t.snapshotLocked(), "", "  ")
	if err != nil {
		return
	}
	data = append(data, '\n')
	dir := filepath.Dir(t.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return
	}
	tmp, err := os.CreateTemp(dir, ".subagents-*.tmp")
	if err != nil {
		return
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return
	}
	if err := tmp.Close(); err != nil {
		return
	}
	if err := os.Rename(tmpName, t.path); err != nil {
		return
	}
	cleanup = false
}

// Close removes the snapshot file and stops any future writes from this
// tracker, so cleanly exited processes leave no stale sub-agent list behind.
func (t *Tracker) Close() {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return
	}
	t.closed = true
	if t.path != "" {
		_ = os.Remove(t.path)
	}
}

// LoadDir reads all valid snapshots under Dir(), pruning files left by dead
// processes when process liveness can be determined, newest first.
func LoadDir() ([]Snapshot, error) {
	return loadDir(Dir())
}

func loadDir(dir string) ([]Snapshot, error) {
	if dir == "" {
		return nil, nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []Snapshot
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		snap, err := LoadFile(path)
		if err != nil {
			continue
		}
		if snap.PID > 0 && !processAlive(snap.PID) {
			_ = os.Remove(path)
			continue
		}
		out = append(out, snap)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Updated > out[j].Updated })
	return out, nil
}

// LoadFile reads one snapshot file.
func LoadFile(path string) (Snapshot, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Snapshot{}, err
	}
	var snap Snapshot
	if err := json.Unmarshal(data, &snap); err != nil {
		return Snapshot{}, err
	}
	if snap.Subagents == nil {
		snap.Subagents = []Subagent{}
	}
	return snap, nil
}

func oneLine(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	if max <= 0 || utf8.RuneCountInString(s) <= max {
		return s
	}
	r := []rune(s)
	if max <= 1 {
		return string(r[:max])
	}
	return string(r[:max-1]) + "…"
}
