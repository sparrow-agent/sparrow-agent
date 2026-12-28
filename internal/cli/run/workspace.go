package run

import (
	"context"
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
type WorkspaceSession struct {
	mu sync.Mutex

	OrigRoot    string
	Manager     *workspace.Manager
	Baseline    *workspace.Baseline
	Candidate   *workspace.Candidate
	Applied     bool
	AppliedDig  string
	Closed      bool
	lastSummary string

	journalDir string
	bundleDir  string
	snap       *agenttool.FileSnapshotRecorder
}

func newWorkspaceSession(origRoot string, mgr *workspace.Manager, base *workspace.Baseline, cand *workspace.Candidate) *WorkspaceSession {
	cfgDir := ConfigDir()
	return &WorkspaceSession{
		OrigRoot:   origRoot,
		Manager:    mgr,
		Baseline:   base,
		Candidate:  cand,
		journalDir: filepath.Join(cfgDir, "workspace-journal"),
		bundleDir:  filepath.Join(cfgDir, "workspace-patches"),
	}
}

// ToolRoot returns the candidate directory where session file and shell tools
// execute. After Close it still returns the former path for diagnostics.
func (s *WorkspaceSession) ToolRoot() string {
	if s == nil || s.Candidate == nil {
		return ""
	}
	return s.Candidate.Dir
}

// mapToolDir maps a directory inside the original project root onto the
// corresponding directory inside the candidate worktree.
func (s *WorkspaceSession) mapToolDir(dir string) string {
	root := s.ToolRoot()
	if root == "" || strings.TrimSpace(dir) == "" {
		return root
	}
	rel, err := filepath.Rel(s.OrigRoot, dir)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return root
	}
	return filepath.Join(root, rel)
}

func (s *WorkspaceSession) diffLocked(ctx context.Context) (*workspace.PatchSet, error) {
	if s.Candidate == nil {
		return nil, fmt.Errorf("workspace: no candidate")
	}
	return workspace.DiffAgainstBaseline(ctx, s.Baseline, s.Candidate.Dir, s.Candidate.ID)
}

// Status returns a concise text summary of the candidate workspace.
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
		state = fmt.Sprintf("applied to original (patch %s)", s.AppliedDig)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "workspace mode: worktree\noriginal repo: %s\ncandidate dir: %s\nbaseline: %s\nchanges vs baseline: %d file(s)\nstate: %s", s.OrigRoot, s.Candidate.Dir, s.Baseline.ID, len(ps.Changes), state)
	if s.Closed {
		b.WriteString(" (closed)")
	}
	if len(s.Baseline.Skipped) > 0 {
		fmt.Fprintf(&b, "\nskipped untracked baseline files (secrets/large files excluded): %s", strings.Join(s.Baseline.Skipped, ", "))
	}
	b.WriteString("\ncommands: /workspace status | diff | apply | discard | recover")
	return b.String()
}

// Diff returns the human-readable patch preview (candidate - baseline).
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
	if s.Applied {
		return fmt.Sprintf("workspace changes already applied to original repository (patch %s)", s.AppliedDig), nil
	}
	ps, err := s.diffLocked(ctx)
	if err != nil {
		return "", err
	}
	if ps.IsEmpty() {
		return "candidate workspace has no changes to apply", nil
	}
	rec, err := workspace.ApplyWithJournal(s.OrigRoot, ps, s.journalDir)
	if err != nil {
		msg := fmt.Sprintf("apply failed (conflicts are never overwritten; any partial writes were rolled back): %v", err)
		if rec != nil && !rec.RolledBack {
			msg += fmt.Sprintf(" — journal %s incomplete; run /workspace recover or inspect %s", rec.ID, s.journalDir)
		}
		return msg, err
	}
	s.Applied = true
	s.AppliedDig = rec.PatchDigest
	msg := fmt.Sprintf("applied %d file change(s) to %s (patch %s, journal %s)", len(ps.Changes), s.OrigRoot, rec.PatchDigest, rec.ID)
	s.lastSummary = msg
	return msg, nil
}

// Apply explicitly applies candidate changes back to the original repository
// with conflict preflight and journaled rollback. Never overwrites conflicts.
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

// Discard resets the candidate worktree back to the frozen baseline. Allowed
// only before the candidate has been applied to the original repository.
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
		// The reset rewrote candidate files itself; clear prior version
		// observations so A3 does not flag the reset as an external edit.
		s.snap.Reset()
	}
	return "candidate workspace reset to frozen baseline; original repository unchanged", nil
}

// Recover rolls back interrupted journaled applies for the original repo.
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

// Close performs final cleanup once. Unapplied non-empty candidate changes are
// either applied (autoApply=true, refusing on conflict) or saved losslessly to
// a timestamped bundle before background jobs are stopped and worktrees
// removed. Calling Close again is a no-op returning the recorded summary.
func (s *WorkspaceSession) Close(ctx context.Context, autoApply bool) (summary string, retErr error) {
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

	var notes []string
	ps, diffErr := s.diffLocked(ctx)
	if diffErr != nil {
		notes = append(notes, fmt.Sprintf("final candidate diff failed: %v", diffErr))
	}
	if !s.Applied && ps != nil && !ps.IsEmpty() {
		if autoApply {
			msg, aerr := s.applyLocked(ctx)
			notes = append(notes, msg)
			if aerr != nil {
				notes = append(notes, s.saveBundleNoteLocked(ps))
				retErr = fmt.Errorf("workspace auto-apply failed: %w", aerr)
			}
		} else {
			notes = append(notes, s.saveBundleNoteLocked(ps))
		}
	} else if s.Applied {
		notes = append(notes, fmt.Sprintf("candidate changes were already applied to original repository (patch %s)", s.AppliedDig))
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

func (s *WorkspaceSession) saveBundleNoteLocked(ps *workspace.PatchSet) string {
	if s.bundleDir == "" {
		return "unapplied candidate changes were discarded (no bundle directory configured)"
	}
	path, err := workspace.SavePatchBundle(s.bundleDir, ps)
	if err != nil {
		return fmt.Sprintf("could not save unapplied patch bundle: %v", err)
	}
	return fmt.Sprintf("unapplied candidate changes saved before cleanup (original repo not overwritten): %s (preview: %s)", path, strings.TrimSuffix(path, ".json")+".patch")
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
