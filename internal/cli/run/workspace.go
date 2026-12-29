package run

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
	"github.com/sparrow-agent/sparrow-agent/internal/runtime"
	"github.com/sparrow-agent/sparrow-agent/internal/workspace"
)

// WorkspaceSession owns one immutable-baseline candidate worktree and its
// explicit apply/discard/recover/exit lifecycle. Methods are goroutine-safe.
// OrigRoot and Candidate.Dir are both git repository top-level roots so patch
// paths and baseline-relative paths line up even when launched from a subdir.
type WorkspaceSession struct {
	mu sync.Mutex

	OrigRoot    string
	Manager     *workspace.Manager
	Baseline    *workspace.Baseline // initial immutable baseline (never mutated)
	Candidate   *workspace.Candidate
	Applied     bool
	AppliedDig  string
	Closed      bool
	lastSummary string

	appliedBaseline *workspace.Baseline // expected original state for remaining diffs
	journalDir      string
	bundleDir       string
	snap            *agenttool.FileSnapshotRecorder
}

func newWorkspaceSession(origRepoTop string, mgr *workspace.Manager, base *workspace.Baseline, cand *workspace.Candidate) *WorkspaceSession {
	cfgDir := ConfigDir()
	return &WorkspaceSession{
		OrigRoot:        origRepoTop,
		Manager:         mgr,
		Baseline:        base,
		Candidate:       cand,
		appliedBaseline: cloneBaselineShallow(base),
		journalDir:      filepath.Join(cfgDir, "workspace-journal"),
		bundleDir:       filepath.Join(cfgDir, "workspace-patches"),
	}
}

func cloneBaselineShallow(b *workspace.Baseline) *workspace.Baseline {
	if b == nil {
		return nil
	}
	cp := *b
	cp.Files = make(map[string]workspace.FileState, len(b.Files))
	for k, v := range b.Files {
		cp.Files[k] = v
	}
	return &cp
}

// ToolRoot returns the candidate worktree root directory.
func (s *WorkspaceSession) ToolRoot() string {
	if s == nil || s.Candidate == nil {
		return ""
	}
	return s.Candidate.Dir
}

// mapToolDir maps a directory inside the original repository onto the
// corresponding directory inside the candidate worktree.
func (s *WorkspaceSession) mapToolDir(dir string) string {
	root := s.ToolRoot()
	if root == "" || strings.TrimSpace(dir) == "" {
		return root
	}
	// Normalize symlink paths (e.g. macOS /var -> /private/var) before Rel.
	canon := func(p string) string {
		if r, err := filepath.EvalSymlinks(p); err == nil {
			return r
		}
		return filepath.Clean(p)
	}
	origRoot := canon(s.OrigRoot)
	inDir := canon(dir)
	rel, err := filepath.Rel(origRoot, inDir)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return root
	}
	return filepath.Join(root, rel)
}

// diffLocked returns remaining unapplied changes: candidate - appliedBaseline.
func (s *WorkspaceSession) diffLocked(ctx context.Context) (*workspace.PatchSet, error) {
	if s.Candidate == nil {
		return nil, fmt.Errorf("workspace: no candidate")
	}
	base := s.appliedBaseline
	if base == nil {
		base = s.Baseline
	}
	return workspace.DiffAgainstBaseline(ctx, base, s.Candidate.Dir, s.Candidate.ID)
}

func (s *WorkspaceSession) Status() string {
	if s == nil {
		return "workspace: direct mode (no isolated candidate)"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	ps, err := s.diffLocked(ctx)
	if err != nil {
		return fmt.Sprintf("workspace: status error: %v", err)
	}
	state := "not applied (original repository unchanged by candidate)"
	if s.Applied {
		state = fmt.Sprintf("applied to original at least once (last patch %s); below are remaining unapplied changes", s.AppliedDig)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "workspace mode: worktree\noriginal repo root: %s\ncandidate root: %s\nbaseline: %s\nunapplied changes: %d file(s)\nstate: %s", s.OrigRoot, s.Candidate.Dir, s.Baseline.ID, len(ps.Changes), state)
	if s.Closed {
		b.WriteString(" (closed)")
	}
	if len(s.Baseline.Skipped) > 0 {
		fmt.Fprintf(&b, "\nskipped untracked baseline files (secrets/large files excluded): %s", strings.Join(s.Baseline.Skipped, ", "))
	}
	if warning, err := workspace.IgnoredWarning(ctx, s.Candidate.Dir); err != nil {
		fmt.Fprintf(&b, "\nWARNING: cannot inspect ignored files: %v", err)
	} else if warning != "" {
		b.WriteString("\n" + warning)
	}
	b.WriteString("\ncommands: /workspace status | diff | apply | discard | recover")
	return b.String()
}

func (s *WorkspaceSession) Diff(ctx context.Context) (string, error) {
	if s == nil {
		return "", fmt.Errorf("workspace: not in worktree mode")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ps, err := s.diffLocked(ctx)
	if err != nil {
		return "", err
	}
	return workspace.FormatPatch(ps), nil
}

func (s *WorkspaceSession) applyLocked(ctx context.Context) (string, error) {
	ps, err := s.diffLocked(ctx)
	if err != nil {
		return "", err
	}
	if ps.IsEmpty() {
		return "candidate workspace has no unapplied changes to apply", nil
	}
	return s.applyPatchLocked(ps)
}

func (s *WorkspaceSession) applyPatchLocked(ps *workspace.PatchSet) (string, error) {
	rec, err := workspace.ApplyWithJournal(s.OrigRoot, ps, s.journalDir)
	if err != nil {
		msg := fmt.Sprintf("apply failed (conflicts are never overwritten; partial writes rolled back when possible): %v", err)
		if rec != nil && !rec.RolledBack {
			msg += fmt.Sprintf(" — journal %s incomplete; run /workspace recover or inspect %s", rec.ID, s.journalDir)
		}
		return msg, err
	}
	// Advance appliedBaseline to the just-applied After states so further edits
	// and subsequent applies compute exact deltas against current original state.
	if s.appliedBaseline == nil {
		s.appliedBaseline = cloneBaselineShallow(s.Baseline)
	}
	for _, c := range ps.Changes {
		switch c.Kind {
		case workspace.ChangeRename:
			s.appliedBaseline.Files[c.OldPath] = workspace.FileState{RelPath: c.OldPath, Deleted: true}
			s.appliedBaseline.Files[c.Path] = afterFileState(c)
		case workspace.ChangeDelete:
			s.appliedBaseline.Files[c.Path] = workspace.FileState{RelPath: c.Path, Deleted: true}
		default:
			s.appliedBaseline.Files[c.Path] = afterFileState(c)
		}
	}
	s.Applied = true
	s.AppliedDig = rec.PatchDigest
	msg := fmt.Sprintf("applied %d file change(s) to %s (patch %s, journal %s)", len(ps.Changes), s.OrigRoot, rec.PatchDigest, rec.ID)
	s.lastSummary = msg
	return msg, nil
}

func afterFileState(c workspace.FileChange) workspace.FileState {
	return workspace.FileState{
		RelPath: c.Path, Kind: c.AfterKind, Mode: c.AfterMode, Digest: c.AfterDig,
		LinkTarget: c.AfterLink, Size: int64(len(c.AfterBytes)), Binary: c.Binary, Content: c.AfterBytes,
	}
}

func (s *WorkspaceSession) Apply(ctx context.Context) (string, error) {
	if s == nil {
		return "", fmt.Errorf("workspace: not in worktree mode")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Closed {
		return "workspace session is already closed", fmt.Errorf("workspace: session closed")
	}
	return s.applyLocked(ctx)
}

func (s *WorkspaceSession) Discard(ctx context.Context) (string, error) {
	if s == nil {
		return "", fmt.Errorf("workspace: not in worktree mode")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Closed {
		return "workspace session is already closed", fmt.Errorf("workspace: session closed")
	}
	if s.Applied {
		return "changes were already applied to the original repository; /workspace discard only resets an unapplied candidate", nil
	}
	if err := s.Manager.ResetCandidate(ctx, s.Candidate); err != nil {
		return fmt.Sprintf("discard failed: %v", err), err
	}
	if s.snap != nil {
		s.snap.Reset()
	}
	return "candidate workspace reset to frozen baseline; original repository unchanged", nil
}

func (s *WorkspaceSession) Recover(ctx context.Context) (string, error) {
	restored, err := workspace.RecoverIncomplete(s.journalDir, s.OrigRoot)
	if err != nil {
		return fmt.Sprintf("workspace recovery incomplete (%d file(s) restored so far): %v", len(restored), err), err
	}
	if len(restored) == 0 {
		return "no incomplete workspace apply journals to recover", nil
	}
	return fmt.Sprintf("recovered interrupted workspace apply: restored %d file(s): %s", len(restored), strings.Join(restored, ", ")), nil
}

// Close performs final cleanup once. Remaining unapplied changes are saved
// losslessly (or applied when autoApply=true) BEFORE destroying the candidate.
// If diffing, applying or bundle-saving fails, Close returns a non-nil error
// AND preserves the candidate worktree on disk so changes can never be silently
// lost. Repeated Close calls after a completed cleanup are no-ops.
func (s *WorkspaceSession) Close(ctx context.Context, autoApply bool) (string, error) {
	return s.CloseWithReview(ctx, autoApply, nil)
}

// CloseWithReview checks the exact final patch after background jobs stop.
func (s *WorkspaceSession) CloseWithReview(ctx context.Context, autoApply bool, gate *ReviewGateSession) (summary string, retErr error) {
	if s == nil {
		return "", nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Closed {
		return s.lastSummary, nil
	}
	defer func() {
		s.Closed = true
		s.lastSummary = summary
	}()

	// Stop and reap candidate background jobs BEFORE computing the final diff,
	// so a late background write cannot slip between diff/bundle and Destroy.
	qctx, qcancel := context.WithTimeout(context.Background(), 10*time.Second)
	s.Manager.Quiesce(qctx, s.Candidate)
	waitErr := qctx.Err()
	qcancel()
	if waitErr != nil {
		return "background jobs did not stop; candidate preserved: " + s.Candidate.Dir, waitErr
	}

	var notes []string
	preserveCandidate := false
	ps, diffErr := s.diffLocked(ctx)
	if diffErr != nil {
		notes = append(notes, fmt.Sprintf("final candidate diff failed (candidate preserved): %v", diffErr))
		retErr = errors.Join(retErr, fmt.Errorf("workspace final diff failed: %w", diffErr))
		preserveCandidate = true
	}
	if !preserveCandidate && ps != nil && !ps.IsEmpty() {
		if autoApply && gate != nil && !gate.gate.AllowsApply(ps) {
			autoApply = false
			retErr = errors.New("--workspace-apply refused: final patch has no matching delivery review")
			notes = append(notes, retErr.Error())
		}
		if autoApply {
			msg, aerr := s.applyPatchLocked(ps)
			notes = append(notes, msg)
			if aerr != nil {
				bundleNote, berr := s.saveBundleLocked(ps)
				notes = append(notes, bundleNote)
				retErr = errors.Join(retErr, fmt.Errorf("workspace auto-apply failed: %w", aerr), berr)
				preserveCandidate = true
			}
		} else {
			bundleNote, berr := s.saveBundleLocked(ps)
			notes = append(notes, bundleNote)
			if berr != nil {
				retErr = errors.Join(retErr, berr)
				preserveCandidate = true
			}
		}
	} else if !preserveCandidate && s.Applied {
		notes = append(notes, fmt.Sprintf("candidate changes were applied to original repository (last patch %s; no remaining unapplied changes)", s.AppliedDig))
	}

	if warning, err := workspace.IgnoredWarning(ctx, s.Candidate.Dir); err != nil {
		preserveCandidate = true
		retErr = errors.Join(retErr, err)
		notes = append(notes, fmt.Sprintf("cannot inspect ignored files: %v", err))
	} else if warning != "" {
		notes = append(notes, warning)
	}
	if preserveCandidate {
		notes = append(notes, fmt.Sprintf("candidate worktree PRESERVED on disk for manual recovery (original repo left intact where conflicts failed): %s", s.Candidate.Dir))
		return strings.Join(notes, "\n"), retErr
	}

	if err := s.Manager.Destroy(ctx, s.Candidate); err != nil {
		notes = append(notes, fmt.Sprintf("worktree cleanup warning: %v", err))
		if retErr == nil {
			retErr = err
		}
	}
	if len(notes) == 0 {
		notes = append(notes, fmt.Sprintf("workspace candidate cleaned up (no unapplied changes): %s", s.Candidate.Dir))
	}
	return strings.Join(notes, "\n"), retErr
}

func (s *WorkspaceSession) saveBundleLocked(ps *workspace.PatchSet) (string, error) {
	if s.bundleDir == "" {
		return "bundle directory is empty (no bundle saved)", errors.New("workspace: bundle directory not configured")
	}
	path, err := workspace.SavePatchBundle(s.bundleDir, ps)
	if err != nil {
		return fmt.Sprintf("failed to save unapplied patch bundle: %v", err), err
	}
	return fmt.Sprintf("unapplied candidate changes saved (original repo not overwritten): %s (preview: %s)", path, strings.TrimSuffix(path, ".json")+".patch"), nil
}

// RegisterWorkspaceCommand installs /workspace when an isolated session exists.
func RegisterWorkspaceCommand(reg *runtime.SlashRegistry, sess *WorkspaceSession) {
	if reg == nil || sess == nil {
		return
	}
	reg.AddBuiltin(runtime.SlashCommand{
		Name:         "workspace",
		ArgumentHint: "[status|diff|apply|discard|recover]",
		Description:  "inspect, apply, or discard the isolated worktree candidate",
		Action: func(args string) string {
			sub := strings.ToLower(strings.TrimSpace(args))
			switch {
			case sub == "" || sub == "status":
				return sess.Status()
			case sub == "diff":
				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
				defer cancel()
				out, err := sess.Diff(ctx)
				if err != nil {
					return "workspace diff error: " + err.Error()
				}
				const maxOut = 24000
				runes := []rune(out)
				if len(runes) > maxOut {
					return string(runes[:maxOut]) + fmt.Sprintf("\n… diff truncated for display (%d runes total)", len(runes))
				}
				return out
			case sub == "apply":
				ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
				defer cancel()
				msg, err := sess.Apply(ctx)
				if err != nil {
					return fmt.Sprintf("%s\nerror: %v", msg, err)
				}
				return msg
			case sub == "discard":
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				msg, err := sess.Discard(ctx)
				if err != nil {
					return fmt.Sprintf("%s\nerror: %v", msg, err)
				}
				return msg
			case sub == "recover":
				msg, err := sess.Recover(context.Background())
				if err != nil {
					return fmt.Sprintf("%s\nerror: %v", msg, err)
				}
				return msg
			default:
				return "usage: /workspace [status|diff|apply|discard|recover]"
			}
		},
	})
}
