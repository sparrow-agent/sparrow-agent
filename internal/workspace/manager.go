package workspace

import (
	"context"
	crand "crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
)

// Candidate is an isolated detached git worktree derived from a frozen
// Baseline with workspace-scoped background jobs and lifecycle context.
type Candidate struct {
	ID         string
	BaselineID string
	Dir        string
	Ctx        context.Context
	Cancel     context.CancelFunc
	Jobs       *agenttool.BashJobStore
	SnapshotID string
	Patch      *PatchSet

	mu        sync.Mutex
	accepting bool
	destroyed bool
	onClose   []func()
}

func (c *Candidate) RegisterCleanup(fn func()) {
	if c == nil || fn == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.onClose = append(c.onClose, fn)
}

func (c *Candidate) Accepting() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.accepting && !c.destroyed
}

type Manager struct {
	BaseDir  string
	Baseline *Baseline

	mu         sync.Mutex
	candidates map[string]*Candidate
	seq        atomic.Int64
}

func NewManager(baseline *Baseline, baseDir string) *Manager {
	if baseDir == "" {
		baseDir = filepath.Join(os.TempDir(), "sparrow-workspaces")
	}
	return &Manager{
		BaseDir:    baseDir,
		Baseline:   baseline,
		candidates: make(map[string]*Candidate),
	}
}

func (m *Manager) CreateCandidate(ctx context.Context, label string) (*Candidate, error) {
	if m == nil || m.Baseline == nil {
		return nil, fmt.Errorf("workspace: manager has no baseline")
	}
	if err := os.MkdirAll(m.BaseDir, 0o700); err != nil {
		return nil, fmt.Errorf("workspace: mkdir base dir: %w", err)
	}
	return m.createAt(ctx, label, "")
}

func (m *Manager) createAt(ctx context.Context, label, dirOverride string) (*Candidate, error) {
	var id, dir string
	for attempt := 0; attempt < 10; attempt++ {
		id = fmt.Sprintf("cand-%d-%s-%s", m.seq.Add(1), uniqueSuffix(), sanitizeLabel(label))
		dir = dirOverride
		if dir == "" {
			dir = filepath.Join(m.BaseDir, m.Baseline.ID+"-"+id)
		}
		if _, err := os.Lstat(dir); os.IsNotExist(err) {
			break
		} else if err != nil {
			return nil, fmt.Errorf("workspace: stat candidate dir: %w", err)
		}
		if dirOverride != "" {
			return nil, fmt.Errorf("workspace: candidate path already exists: %s", dir)
		}
	}
	if _, err := gitOutput(ctx, m.Baseline.RepoRoot, "-c", "core.hooksPath="+os.DevNull, "worktree", "add", "--detach", dir, m.Baseline.BaseCommit); err != nil {
		return nil, fmt.Errorf("workspace: create worktree: %w", err)
	}
	if err := applyBaselineOverlay(m.Baseline, dir); err != nil {
		_, _ = gitOutput(context.Background(), m.Baseline.RepoRoot, "worktree", "remove", "--force", dir)
		_ = os.RemoveAll(dir)
		return nil, err
	}

	wsCtx, wsCancel := context.WithCancel(context.Background())
	jobs := agenttool.NewBashJobStoreWithContext(wsCtx)
	cand := &Candidate{
		ID: id, BaselineID: m.Baseline.ID, Dir: dir,
		Ctx: wsCtx, Cancel: wsCancel, Jobs: jobs, accepting: true,
	}
	m.mu.Lock()
	m.candidates[id] = cand
	m.mu.Unlock()
	return cand, nil
}

// ResetCandidate destroys candidate's worktree directory and background jobs
// and recreates a fresh worktree from the same immutable Baseline at the exact
// same directory path, keeping Candidate's Jobs store usable (with a fresh
// context) so callers' bound file/shell tools continue to work unchanged.
func (m *Manager) ResetCandidate(ctx context.Context, cand *Candidate) error {
	if m == nil || m.Baseline == nil || cand == nil {
		return nil
	}
	cand.mu.Lock()
	if cand.destroyed {
		cand.mu.Unlock()
		return fmt.Errorf("workspace: candidate already destroyed")
	}
	cand.accepting = false
	oldCancel := cand.Cancel
	cleanups := cand.onClose
	cand.onClose = nil
	cand.mu.Unlock()

	if oldCancel != nil {
		oldCancel()
	}
	waitCtx, cancelWait := context.WithTimeout(context.Background(), 5*time.Second)
	if cand.Jobs != nil {
		_ = cand.Jobs.KillAndWait(waitCtx)
	}
	cancelWait()
	for _, fn := range cleanups {
		fn()
	}

	_, _ = gitOutput(context.Background(), m.Baseline.RepoRoot, "worktree", "remove", "--force", cand.Dir)
	_ = os.RemoveAll(cand.Dir)
	_, _ = gitOutput(context.Background(), m.Baseline.RepoRoot, "worktree", "prune")

	if _, err := gitOutput(ctx, m.Baseline.RepoRoot, "worktree", "add", "--detach", cand.Dir, m.Baseline.BaseCommit); err != nil {
		return fmt.Errorf("workspace: recreate candidate worktree: %w", err)
	}
	if err := applyBaselineOverlay(m.Baseline, cand.Dir); err != nil {
		return fmt.Errorf("workspace: reapply baseline overlay: %w", err)
	}
	wsCtx, wsCancel := context.WithCancel(context.Background())
	cand.mu.Lock()
	cand.Ctx, cand.Cancel = wsCtx, wsCancel
	cand.Patch = nil
	cand.SnapshotID = ""
	cand.accepting = true
	cand.mu.Unlock()
	if cand.Jobs != nil {
		cand.Jobs.SetBaseContext(wsCtx)
	}
	return nil
}

func (m *Manager) FreezeCandidate(ctx context.Context, cand *Candidate) (*PatchSet, string, error) {
	if cand == nil {
		return nil, "", fmt.Errorf("workspace: nil candidate")
	}
	ps, err := DiffAgainstBaseline(ctx, m.Baseline, cand.Dir, cand.ID)
	if err != nil {
		return nil, "", err
	}
	sum := sha256.Sum256([]byte(m.Baseline.ID + ":" + ps.Digest()))
	snapID := "snap-" + hex.EncodeToString(sum[:])[:16]
	cand.mu.Lock()
	cand.Patch = ps
	cand.SnapshotID = snapID
	cand.mu.Unlock()
	return ps, snapID, nil
}

// Quiesce stops accepting new work on the candidate, cancels its context and
// closes and waits for its background Bash jobs to be reaped (bounded by ctx).
// It is idempotent and used both before final diff/cleanup and by Destroy.
func (m *Manager) Quiesce(ctx context.Context, cand *Candidate) {
	if cand == nil {
		return
	}
	cand.mu.Lock()
	cand.accepting = false
	cancel := cand.Cancel
	cand.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if cand.Jobs != nil {
		waitCtx := ctx
		if waitCtx == nil {
			var c context.CancelFunc
			waitCtx, c = context.WithTimeout(context.Background(), 5*time.Second)
			defer c()
		}
		cand.Jobs.CloseAndWait(waitCtx)
	}
}

// Destroy stops the candidate in strict order: stop accepting work, cancel
// workspace context (workers and background job roots), kill and wait for
// background jobs to be reaped, run cleanup hooks, remove worktree & dir.
func (m *Manager) Destroy(ctx context.Context, cand *Candidate) error {
	if m == nil || cand == nil {
		return nil
	}
	cand.mu.Lock()
	if cand.destroyed {
		cand.mu.Unlock()
		return nil
	}
	cand.accepting = false
	cand.destroyed = true
	cleanups := append(([]func())(nil), cand.onClose...)
	cand.onClose = nil
	cand.mu.Unlock()

	m.Quiesce(ctx, cand)
	for _, fn := range cleanups {
		fn()
	}

	_, rmErr := gitOutput(context.Background(), m.Baseline.RepoRoot, "worktree", "remove", "--force", cand.Dir)
	_ = os.RemoveAll(cand.Dir)
	_, _ = gitOutput(context.Background(), m.Baseline.RepoRoot, "worktree", "prune")

	m.mu.Lock()
	delete(m.candidates, cand.ID)
	m.mu.Unlock()
	if _, err := os.Stat(cand.Dir); os.IsNotExist(err) {
		return nil
	}
	return rmErr
}

func (m *Manager) DestroyAll(ctx context.Context) {
	if m == nil {
		return
	}
	m.mu.Lock()
	all := make([]*Candidate, 0, len(m.candidates))
	for _, c := range m.candidates {
		all = append(all, c)
	}
	m.mu.Unlock()
	for _, c := range all {
		_ = m.Destroy(ctx, c)
	}
}

func uniqueSuffix() string {
	var b [6]byte
	if _, err := crand.Read(b[:]); err == nil {
		return hex.EncodeToString(b[:])
	}
	return fmt.Sprintf("%x", time.Now().UnixNano())
}

func sanitizeLabel(s string) string {
	if s == "" {
		return "c"
	}
	out := make([]byte, 0, 20)
	for i := 0; i < len(s) && len(out) < 20; i++ {
		ch := s[i]
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '-' || ch == '_' {
			out = append(out, ch)
		}
	}
	if len(out) == 0 {
		return "c"
	}
	return string(out)
}
