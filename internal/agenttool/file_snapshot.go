// This file implements FileSnapshotRecorder, the edit-rewind journal backing the
// /rewind command. The mutation seam captures pre-write bytes and only
// journals completed changes. Commit groups snapshots from the current turn
// into a RestorePoint tagged with the conversation leaf that preceded the turn.
// Restore replays a suffix of the restore points in reverse to roll the working
// tree back to an earlier state, mirroring Claude Code's Esc-Esc rewind. The
// journal is in-memory and scoped to the running session; write/edit mutations
// are captured via pre-mutation file snapshots, and foreground bash mutations
// inside a git repository are captured via shadow-index git trees (never
// touching the user's real .git/index or commit history).
package agenttool

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// snapshotMaxBytes caps how large a file may be for its prior content to be held
// in the rewind journal. A file above this is still recorded (so rewind knows it
// changed) but its content is not retained, and rewind reports it as skipped
// rather than clobbering it with stale bytes.
const snapshotMaxBytes = 16 * 1024 * 1024

// fileSnapshot is the pre-mutation state of a single file: its content before the
// first write/edit of a turn, or a marker that it did not yet exist (so rewind
// deletes it). TooLarge marks a file that exceeded snapshotMaxBytes, whose
// content was not retained.
type fileSnapshot struct {
	Path          string
	Existed       bool
	TooLarge      bool
	Content       []byte
	before, after fileVersion
	afterGitOID   string
	conflict      bool
	beforeGit     bool
}

// RestorePoint is one turn's worth of file snapshots (and optional git
// shadow-index state for bash mutations) plus the conversation leaf that
// preceded the turn. Rewinding to it restores every file to its pre-turn state
// and moves the active conversation leaf back to LeafID.
type RestorePoint struct {
	Seq             int
	Time            time.Time
	LeafID          string
	Label           string
	Snapshots       []fileSnapshot
	GitRoot         string
	GitBaseTree     string
	GitAfterTree    string
	GitChangedPaths []string
}

// FileCount returns the number of unique files touched by this restore point
// across both write/edit snapshots and git shadow-index diffs.
func (p RestorePoint) FileCount() int {
	seen := make(map[string]struct{}, len(p.Snapshots)+len(p.GitChangedPaths))
	for _, s := range p.Snapshots {
		seen[filepath.Clean(s.Path)] = struct{}{}
	}
	for _, rel := range p.GitChangedPaths {
		if p.GitRoot != "" {
			seen[filepath.Clean(filepath.Join(p.GitRoot, filepath.FromSlash(rel)))] = struct{}{}
		} else {
			seen[rel] = struct{}{}
		}
	}
	return len(seen)
}

// FileSnapshotRecorder captures prior file content before write/edit mutations
// and optional git shadow-index tree snapshots around foreground bash commands,
// grouping them into per-turn RestorePoints. Its methods are safe for
// concurrent use.
type FileSnapshotRecorder struct {
	mu sync.Mutex
	// OnChange is optional, set before use. It receives the canonical path
	// after successful mutations and restores, outside the journal lock.
	OnChange     func(string)
	listeners    []func(string)
	epoch        uint64
	versions     map[string]*observation
	pending      map[string]fileSnapshot // absolute path -> first snapshot this turn
	order        []string                // first-touch order within the turn
	points       []RestorePoint
	nextSeq      int
	gitRoot      string
	turnBaseTree string
}

// AddChangeListener registers an additional listener invoked with the
// canonical path after successful mutations and restores (in addition to the
// single OnChange callback). Listeners run outside the journal lock.
func (r *FileSnapshotRecorder) AddChangeListener(fn func(string)) {
	if r == nil || fn == nil {
		return
	}
	r.mu.Lock()
	r.listeners = append(r.listeners, fn)
	r.mu.Unlock()
}

func (r *FileSnapshotRecorder) notifyChange(path string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	cb := r.OnChange
	listeners := append([]func(string){}, r.listeners...)
	r.mu.Unlock()
	if cb != nil {
		cb(path)
	}
	for _, fn := range listeners {
		fn(path)
	}
}

// NewFileSnapshotRecorder returns an empty recorder ready to record the first
// turn's mutations.
func NewFileSnapshotRecorder() *FileSnapshotRecorder {
	return &FileSnapshotRecorder{pending: map[string]fileSnapshot{}, nextSeq: 1}
}

// EnableGit activates shadow-index git snapshots for foreground bash commands
// when dir lies inside a git work tree. Returns true when enabled.
func (r *FileSnapshotRecorder) EnableGit(dir string) bool {
	if r == nil || strings.TrimSpace(dir) == "" {
		return false
	}
	cmd := exec.Command("git", "rev-parse", "--show-toplevel")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return false
	}
	root := strings.TrimSpace(string(out))
	if root == "" {
		return false
	}
	r.mu.Lock()
	r.gitRoot = filepath.Clean(root)
	r.mu.Unlock()
	return true
}

// GitRoot returns the detected git work-tree root, or "" when git snapshots
// are inactive.
func (r *FileSnapshotRecorder) GitRoot() string {
	if r == nil {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.gitRoot
}

// BeforeBash captures the current git shadow-index tree before a foreground
// bash command runs, storing the turn's earliest baseline if unset. Returns ""
// when git snapshots are inactive or capture fails.
func (r *FileSnapshotRecorder) BeforeBash() string {
	root := r.GitRoot()
	if root == "" {
		return ""
	}
	tree, err := captureGitTree(root)
	if err != nil {
		return ""
	}
	r.mu.Lock()
	if r.turnBaseTree == "" {
		r.turnBaseTree = tree
	}
	r.mu.Unlock()
	return tree
}

// AfterBash captures the git shadow-index tree after a foreground bash command
// completes and returns repo-relative slash paths that changed since beforeTree.
func (r *FileSnapshotRecorder) AfterBash(beforeTree string) []string {
	changed, _ := r.AfterBashWithDiff(beforeTree, 0)
	return changed
}

// AfterBashWithDiff captures the git shadow-index tree after a foreground bash
// command completes, returning changed repo-relative slash paths and (when
// maxDiffBytes > 0) a bounded unified diff between beforeTree and afterTree.
// When changes are detected it notifies registered change listeners outside the
// journal lock so delivery gates and semantic trackers stay accurate.
func (r *FileSnapshotRecorder) AfterBashWithDiff(beforeTree string, maxDiffBytes int) (changed []string, diff string) {
	if beforeTree == "" {
		return nil, ""
	}
	root := r.GitRoot()
	if root == "" {
		return nil, ""
	}
	afterTree, err := captureGitTree(root)
	if err != nil || afterTree == beforeTree {
		return nil, ""
	}
	changed, err = gitDiffTreePaths(root, beforeTree, afterTree)
	if err != nil || len(changed) == 0 {
		return nil, ""
	}
	if maxDiffBytes > 0 {
		diff = gitDiffTreePatch(root, beforeTree, afterTree, maxDiffBytes)
	}
	for _, rel := range changed {
		abs := filepath.Clean(filepath.Join(root, filepath.FromSlash(rel)))
		r.notifyChange(abs)
	}
	return changed, diff
}

func gitDiffTreePatch(repoRoot, fromTree, toTree string, maxBytes int) string {
	cmd := exec.Command("git", "diff-tree", "-p", "--no-color", "--no-ext-diff", fromTree, toTree)
	cmd.Dir = repoRoot
	out, err := cmd.Output()
	if err != nil || len(out) == 0 {
		return ""
	}
	if len(out) <= maxBytes {
		return string(out)
	}
	cut := bytes.LastIndexByte(out[:maxBytes], '\n')
	if cut <= 0 {
		cut = maxBytes
	}
	return string(out[:cut]) + "\n... (diff truncated)"
}

// Record captures the current on-disk state of absPath before it is mutated. Only
// the first call for a given path within a turn is retained, so the snapshot
// reflects the state at the turn's start (later mutations in the same turn are
// rolled back to that same baseline). A nil recorder is a no-op, so tools can
// hold an always-safe optional handle.
func (r *FileSnapshotRecorder) Record(absPath string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if real, err := evalSymlinksPreserveMissing(absPath); err == nil {
		absPath = real
	}
	if _, seen := r.pending[absPath]; seen {
		return
	}
	snap, err := inspectFile(absPath, true)
	if err != nil {
		snap.conflict = true
	}
	snap.beforeGit = r.turnBaseTree == ""
	r.pending[absPath] = snap
	r.order = append(r.order, absPath)
}

// PreChangeContent returns the content captured before the first pending
// mutation of path in the current uncommitted snapshot batch (used by delivery
// verification for non-git before/after diffs). existed=false with ok=true means
// the file did not exist before the mutation. Returns ok=false when there is no
// retained pre-image (never recorded, committed, or too large).
func (r *FileSnapshotRecorder) PreChangeContent(path string) (content []byte, existed, ok bool) {
	if r == nil {
		return nil, false, false
	}
	if real, err := evalSymlinksPreserveMissing(path); err == nil {
		path = real
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	s, found := r.pending[path]
	if !found || s.TooLarge {
		return nil, false, false
	}
	if !s.Existed {
		return nil, false, true
	}
	return append([]byte(nil), s.Content...), true, true
}

// Commit closes the current turn: if any files were recorded (via write/edit
// snapshots or git shadow-index changes from bash) it appends a RestorePoint
// tagged with leafID and label, then clears the pending buffer. A turn that
// mutated no files creates no restore point. It reports whether a restore point
// was created.
func (r *FileSnapshotRecorder) Commit(leafID, label string) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	snaps := make([]fileSnapshot, 0, len(r.order))
	for _, p := range r.order {
		s := r.pending[p]
		if !s.after.exists {
			// Legacy Record callers mutate outside the tool seam.
			current, err := inspectFile(p, false)
			if err != nil {
				s.conflict = true
			}
			s.after = current.before
			if r.gitRoot != "" && current.before.exists && !s.conflict {
				s.afterGitOID = gitHashFile(r.gitRoot, p, current.before)
			}
		}
		snaps = append(snaps, s)
	}
	baseTree := r.turnBaseTree
	gitRoot := r.gitRoot
	r.pending = map[string]fileSnapshot{}
	r.order = nil
	r.turnBaseTree = ""
	r.mu.Unlock()

	var gitChanged []string
	var recordedTree string
	var afterTree string
	if baseTree != "" && gitRoot != "" {
		if curTree, err := captureGitTree(gitRoot); err == nil && curTree != baseTree {
			if changed, derr := gitDiffTreePaths(gitRoot, baseTree, curTree); derr == nil && len(changed) > 0 {
				gitChanged = changed
				recordedTree = baseTree
				afterTree = curTree
			}
		}
	}
	if len(snaps) == 0 && len(gitChanged) == 0 {
		return false
	}

	r.mu.Lock()
	r.points = append(r.points, RestorePoint{
		Seq:             r.nextSeq,
		Time:            time.Now().UTC(),
		LeafID:          leafID,
		Label:           label,
		Snapshots:       snaps,
		GitRoot:         gitRoot,
		GitBaseTree:     recordedTree,
		GitAfterTree:    afterTree,
		GitChangedPaths: gitChanged,
	})
	r.nextSeq++
	r.mu.Unlock()
	return true
}

// Points returns a copy of the committed restore points, oldest first.
func (r *FileSnapshotRecorder) Points() []RestorePoint {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]RestorePoint, len(r.points))
	for i, point := range r.points {
		out[i] = point
		out[i].Snapshots = append([]fileSnapshot(nil), point.Snapshots...)
		out[i].GitChangedPaths = append([]string(nil), point.GitChangedPaths...)
	}
	return out
}

// Restore rolls the working tree back to the state before the restore point at
// index idx (0-based into the Points slice). It replays that point and every
// later point in reverse, restoring each file's prior content (or deleting files
// that did not exist), then drops those points from the journal so the next
// rewind starts from the new tip. It returns the conversation leaf to switch to
// (the target point's LeafID), the list of restored file paths, and any
// non-fatal warnings (e.g. files skipped because they were too large or a
// restore write failed).
func (r *FileSnapshotRecorder) Restore(idx int) (leafID string, restored []string, warnings []string, err error) {
	leafID, restored, warnings, err = r.RestoreFiles(idx)
	if err == nil && len(warnings) == 0 {
		r.DiscardFrom(idx)
	}
	return
}

// RestoreFiles keeps the journal until the caller has also persisted the
// conversation cursor. Partial restores may be retried without losing points.
func (r *FileSnapshotRecorder) RestoreFiles(idx int) (leafID string, restored, warnings []string, err error) {
	if r == nil {
		return "", nil, nil, fmt.Errorf("no restore points")
	}
	var changed []string
	defer func() {
		for _, path := range changed {
			r.notifyChange(path)
		}
	}()
	r.mu.Lock()
	defer r.mu.Unlock()
	if idx < 0 || idx >= len(r.points) {
		return "", nil, nil, fmt.Errorf("restore point %d out of range", idx+1)
	}

	// Keep the earliest baseline and latest expected contents for write/edit
	// snapshots first so git restore can recognize files updated by a later
	// write/edit turn without flagging them as external edits.
	targets := map[string]fileSnapshot{}
	latest := map[string]*fileSnapshot{}
	firstSnapIdx := map[string]int{}
	lastSnapIdx := map[string]int{}
	var paths []string
	for i := idx; i < len(r.points); i++ {
		point := r.points[i]
		for j, s := range point.Snapshots {
			latest[s.Path] = &point.Snapshots[j]
			lastSnapIdx[s.Path] = i
			if first, ok := targets[s.Path]; ok {
				first.conflict = first.conflict || s.conflict || first.after != s.before
				first.after = s.after
				targets[s.Path] = first
			} else {
				targets[s.Path] = s
				firstSnapIdx[s.Path] = i
				paths = append(paths, s.Path)
			}
		}
	}

	// If any point from idx onward recorded a git shadow-index baseline, restore
	// the tracked paths against the earliest baseline tree, skipping any file
	// modified externally between consecutive turns or since the recorded
	// post-turn state.
	var gitRoot, targetTree string
	firstGitIdx := -1
	gitPathSet := map[string]struct{}{}
	expectedEntry := map[string]string{}
	lastGitTouchIdx := map[string]int{}
	gitConflict := map[string]bool{}
	gitMetaErr := ""
	hasContinuousSnapChain := func(abs, rel string, fromIdx, toIdx int, prevEntry string, matchEnd func(fileSnapshot) bool, includeEndBeforeGit bool) bool {
		if targets[abs].conflict {
			return false
		}
		var chain []fileSnapshot
		for k := fromIdx + 1; k < toIdx; k++ {
			for _, s := range r.points[k].Snapshots {
				if filepath.Clean(s.Path) == abs {
					chain = append(chain, s)
				}
			}
		}
		if toIdx > fromIdx && toIdx < len(r.points) {
			for _, s := range r.points[toIdx].Snapshots {
				if filepath.Clean(s.Path) != abs {
					continue
				}
				if includeEndBeforeGit && !s.beforeGit {
					continue
				}
				chain = append(chain, s)
			}
		}
		if len(chain) == 0 {
			return false
		}
		for _, s := range chain {
			if s.conflict {
				return false
			}
		}
		if !gitEntryMatchesSnapshotBefore(gitRoot, rel, prevEntry, chain[0]) {
			return false
		}
		for m := 0; m < len(chain)-1; m++ {
			if chain[m].after != chain[m+1].before {
				return false
			}
		}
		return matchEnd(chain[len(chain)-1])
	}
	for i := idx; i < len(r.points); i++ {
		pt := r.points[i]
		if pt.GitBaseTree != "" && pt.GitRoot != "" {
			if targetTree == "" {
				gitRoot = pt.GitRoot
				targetTree = pt.GitBaseTree
				firstGitIdx = i
			}
			if pt.GitAfterTree != "" {
				ptBaseEntries, berr := gitTreeEntries(gitRoot, pt.GitBaseTree)
				ptAfterEntries, aerr := gitTreeEntries(gitRoot, pt.GitAfterTree)
				if berr != nil || aerr != nil {
					gitMetaErr = fmt.Sprintf("git ls-tree failed: base=%v after=%v", berr, aerr)
					break
				}
				for rel, prev := range expectedEntry {
					if ptBaseEntries[rel] != prev {
						abs := filepath.Clean(filepath.Join(gitRoot, filepath.FromSlash(rel)))
						endEntry := ptBaseEntries[rel]
						matchEnd := func(last fileSnapshot) bool {
							return gitEntryMatchesSnapshotAfter(gitRoot, rel, endEntry, last)
						}
						if !hasContinuousSnapChain(abs, rel, lastGitTouchIdx[rel], i, prev, matchEnd, true) {
							gitConflict[rel] = true
						}
					}
				}
				for _, rel := range pt.GitChangedPaths {
					expectedEntry[rel] = ptAfterEntries[rel]
					lastGitTouchIdx[rel] = i
				}
			}
		}
		for _, rel := range pt.GitChangedPaths {
			gitPathSet[rel] = struct{}{}
		}
	}
	gitHandled := map[string]bool{}
	if gitMetaErr != "" {
		warnings = append(warnings, gitMetaErr)
	} else if targetTree != "" && gitRoot != "" {
		curTree, err := captureGitTree(gitRoot)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("git snapshot failed: %v", err))
		} else {
			curEntries, cerr := gitTreeEntries(gitRoot, curTree)
			baseEntries, berr := gitTreeEntries(gitRoot, targetTree)
			if cerr != nil || berr != nil {
				warnings = append(warnings, fmt.Sprintf("git ls-tree failed: cur=%v base=%v", cerr, berr))
			} else {
				sorted := make([]string, 0, len(gitPathSet))
				for rel := range gitPathSet {
					sorted = append(sorted, rel)
				}
				sort.Strings(sorted)
				var safePaths []string
				for _, rel := range sorted {
					abs := filepath.Clean(filepath.Join(gitRoot, filepath.FromSlash(rel)))
					if gitConflict[rel] {
						warnings = append(warnings, fmt.Sprintf("%s: skipped (changed externally)", abs))
						gitHandled[abs] = true
						continue
					}
					curEntry := curEntries[rel]
					baseEntry := baseEntries[rel]
					if curEntry == baseEntry {
						gitHandled[abs] = true
						continue
					}
					if exp, hasExp := expectedEntry[rel]; hasExp {
						matchesLaterSnap := false
						if curEntry != exp {
							if s, ierr := inspectFile(abs, false); ierr == nil {
								matchEnd := func(last fileSnapshot) bool { return last.after == s.before }
								matchesLaterSnap = hasContinuousSnapChain(abs, rel, lastGitTouchIdx[rel], len(r.points)-1, exp, matchEnd, false)
							}
						}
						if curEntry != exp && !matchesLaterSnap {
							warnings = append(warnings, fmt.Sprintf("%s: skipped (changed externally)", abs))
							gitHandled[abs] = true
							continue
						}
					}
					safePaths = append(safePaths, rel)
				}
				gRestored, gWarnings, _ := gitRestoreFromTree(gitRoot, targetTree, safePaths)
				warnings = append(warnings, gWarnings...)
				for _, abs := range gRestored {
					clean := filepath.Clean(abs)
					gitHandled[clean] = true
					restored = append(restored, abs)
					changed = append(changed, abs)
					if s, ierr := inspectFile(clean, false); ierr == nil {
						r.observe(clean, observation{version: s.before})
					} else {
						delete(r.versions, clean)
					}
				}
			}
		}
	}

	for _, p := range paths {
		s := targets[p]
		clean := filepath.Clean(p)
		if gitHandled[clean] && (firstGitIdx < firstSnapIdx[p] || (firstGitIdx == firstSnapIdx[p] && !s.beforeGit)) {
			if cur, ierr := inspectFile(clean, false); ierr == nil {
				latest[p].after = cur.before
				latest[p].afterGitOID = gitHashFile(r.gitRoot, clean, cur.before)
			}
			continue
		}
		mutated, w := applySnapshot(s)
		if w != "" {
			warnings = append(warnings, w)
			continue
		}
		if mutated {
			changed = append(changed, p)
		}
		restored = append(restored, p)
		// The journal survives a partial rewind. Subsequent turns must
		// descend from the restored bytes, not the pre-rewind tip.
		latest[p].after = s.before
		latest[p].afterGitOID = gitHashFile(r.gitRoot, clean, s.before)
		r.observe(p, observation{version: s.before})
	}
	return r.points[idx].LeafID, restored, warnings, nil
}

// DiscardFrom finalizes a completed rewind.
func (r *FileSnapshotRecorder) DiscardFrom(idx int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if idx < 0 || idx >= len(r.points) {
		return
	}
	clear(r.points[idx:])
	r.points = r.points[:idx]
	r.nextSeq = idx + 1
}

// Reset drops all pending and committed restore points and resets the sequence
// counter, ready for a fresh or resumed session. gitRoot is preserved so
// shadow-index tracking stays active across /clear and /resume. A nil recorder
// is a no-op.
func (r *FileSnapshotRecorder) Reset() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pending = map[string]fileSnapshot{}
	r.order = nil
	r.points = nil
	r.versions = nil
	r.turnBaseTree = ""
	r.epoch++
	r.nextSeq = 1
}

// applySnapshot restores one file to its recorded prior state: rewrite the prior
// content, or delete the file if it did not exist before. It returns a warning
// string when the file cannot be safely restored (too large to have retained
// content, or a filesystem error), or "" on success.
func applySnapshot(s fileSnapshot) (bool, string) {
	if s.TooLarge {
		return false, fmt.Sprintf("%s: skipped (too large to snapshot; left unchanged)", s.Path)
	}
	current, err := inspectFile(s.Path, false)
	if err != nil {
		return false, fmt.Sprintf("%s: skipped (%v)", s.Path, err)
	}
	if s.conflict || (current.before != s.after && current.before != s.before) {
		return false, fmt.Sprintf("%s: skipped (changed externally)", s.Path)
	}
	if current.before == s.before {
		return false, ""
	}
	if !s.Existed {
		if err := os.Remove(s.Path); err != nil && !os.IsNotExist(err) {
			return false, fmt.Sprintf("%s: could not delete: %v", s.Path, err)
		}
	} else if err := publishFile(s.Path, s.Content, s.after); err != nil {
		return false, fmt.Sprintf("%s: could not restore: %v", s.Path, err)
	}
	return true, ""
}

// withShadowIndex runs fn with a temporary GIT_INDEX_FILE so shadow-index
// operations never touch the user's real .git/index.
func withShadowIndex(fn func(env []string) error) error {
	tmpDir, err := os.MkdirTemp("", "sparrow-idx-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)
	// Do not pre-create the file; git treats an empty 0-byte index as corrupt.
	idxPath := filepath.Join(tmpDir, "index")
	env := append(os.Environ(), "GIT_INDEX_FILE="+idxPath)
	return fn(env)
}

func captureGitTree(repoRoot string) (string, error) {
	var tree string
	err := withShadowIndex(func(env []string) error {
		add := exec.Command("git", "add", "-A")
		add.Dir = repoRoot
		add.Env = env
		if out, err := add.CombinedOutput(); err != nil {
			return fmt.Errorf("git add -A: %w: %s", err, strings.TrimSpace(string(out)))
		}
		wt := exec.Command("git", "write-tree")
		wt.Dir = repoRoot
		wt.Env = env
		out, err := wt.Output()
		if err != nil {
			return fmt.Errorf("git write-tree: %w", err)
		}
		tree = strings.TrimSpace(string(out))
		return nil
	})
	return tree, err
}

func parseNULPaths(data []byte) []string {
	if len(data) == 0 {
		return nil
	}
	parts := bytes.Split(data, []byte{0})
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if len(p) > 0 {
			out = append(out, string(p))
		}
	}
	return out
}

func gitDiffTreePaths(repoRoot, fromTree, toTree string) ([]string, error) {
	cmd := exec.Command("git", "diff-tree", "-r", "--name-only", "-z", fromTree, toTree)
	cmd.Dir = repoRoot
	out, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	return parseNULPaths(out), nil
}

func gitBlobOID(entry string) (string, bool) {
	fields := strings.Fields(entry)
	if len(fields) != 3 || fields[1] != "blob" {
		return "", false
	}
	return fields[2], true
}

func gitCatFileHash(repoRoot string, args ...string) (fileVersion, error) {
	cmd := exec.Command("git", append([]string{"cat-file"}, args...)...)
	cmd.Dir = repoRoot
	h := sha256.New()
	cmd.Stdout = h
	if err := cmd.Run(); err != nil {
		return fileVersion{}, err
	}
	var sum [sha256.Size]byte
	copy(sum[:], h.Sum(nil))
	return fileVersion{exists: true, digest: sum}, nil
}

// gitEntryMatchesVersion compares a git ls-tree blob entry against a
// working-tree fileVersion digest. It checks the raw stored blob first, then
// the smudged/filtered working-tree form so repositories with core.autocrlf or
// clean/smudge filters stay aligned.
func gitEntryMatchesVersion(repoRoot, rel, entry string, want fileVersion) bool {
	if entry == "" {
		return !want.exists
	}
	if !want.exists {
		return false
	}
	oid, ok := gitBlobOID(entry)
	if !ok {
		return false
	}
	if raw, err := gitCatFileHash(repoRoot, "blob", oid); err == nil && raw == want {
		return true
	}
	if filtered, err := gitCatFileHash(repoRoot, "--filters", "--path="+rel, oid); err == nil && filtered == want {
		return true
	}
	return false
}

func gitRelPath(repoRoot, absPath string) (string, bool) {
	if repoRoot == "" {
		return "", false
	}
	if real, err := evalSymlinksPreserveMissing(repoRoot); err == nil {
		repoRoot = real
	}
	if real, err := evalSymlinksPreserveMissing(absPath); err == nil {
		absPath = real
	}
	rel, err := filepath.Rel(repoRoot, absPath)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	return filepath.ToSlash(rel), true
}

func gitHashReader(repoRoot, rel string, src io.Reader) string {
	cmd := exec.Command("git", "hash-object", "--stdin", "--path="+rel)
	cmd.Dir = repoRoot
	cmd.Stdin = src
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func gitHashBytes(repoRoot, absPath string, data []byte) string {
	rel, ok := gitRelPath(repoRoot, absPath)
	if !ok {
		return ""
	}
	return gitHashReader(repoRoot, rel, bytes.NewReader(data))
}

func gitHashFile(repoRoot, absPath string, expected fileVersion) string {
	if repoRoot == "" || !expected.exists {
		return ""
	}
	rel, ok := gitRelPath(repoRoot, absPath)
	if !ok {
		return ""
	}
	f, err := os.Open(absPath)
	if err != nil {
		return ""
	}
	defer f.Close()
	h := sha256.New()
	oid := gitHashReader(repoRoot, rel, io.TeeReader(f, h))
	if oid == "" {
		return ""
	}
	var sum [sha256.Size]byte
	copy(sum[:], h.Sum(nil))
	if sum != expected.digest {
		return ""
	}
	return oid
}

// gitEntryMatchesSnapshotBefore also handles one-way clean filters (such as
// core.autocrlf=input on a CRLF file) by hashing the retained pre-image bytes
// through git hash-object with the path's filter rules.
func gitEntryMatchesSnapshotBefore(repoRoot, rel, entry string, s fileSnapshot) bool {
	if gitEntryMatchesVersion(repoRoot, rel, entry, s.before) {
		return true
	}
	if entry == "" || !s.Existed || s.TooLarge {
		return false
	}
	oid, ok := gitBlobOID(entry)
	if !ok {
		return false
	}
	return gitHashReader(repoRoot, rel, bytes.NewReader(s.Content)) == oid
}

// gitEntryMatchesSnapshotAfter mirrors gitEntryMatchesSnapshotBefore for the
// end of a snapshot chain crossing into a git tree boundary, comparing the
// clean-filtered afterGitOID when raw/smudged hashes differ.
func gitEntryMatchesSnapshotAfter(repoRoot, rel, entry string, s fileSnapshot) bool {
	if gitEntryMatchesVersion(repoRoot, rel, entry, s.after) {
		return true
	}
	if entry == "" || !s.after.exists || s.afterGitOID == "" {
		return false
	}
	oid, ok := gitBlobOID(entry)
	return ok && oid == s.afterGitOID
}

func gitTreeEntries(repoRoot, tree string) (map[string]string, error) {
	cmd := exec.Command("git", "ls-tree", "-r", "-z", tree)
	cmd.Dir = repoRoot
	out, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	entries := map[string]string{}
	for _, rec := range bytes.Split(out, []byte{0}) {
		if len(rec) == 0 {
			continue
		}
		tab := bytes.IndexByte(rec, '\t')
		if tab <= 0 || tab+1 >= len(rec) {
			continue
		}
		entries[string(rec[tab+1:])] = string(rec[:tab])
	}
	return entries, nil
}

func gitTreeFileSet(repoRoot, tree string) (map[string]struct{}, error) {
	cmd := exec.Command("git", "ls-tree", "-r", "--name-only", "-z", tree)
	cmd.Dir = repoRoot
	out, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	paths := parseNULPaths(out)
	set := make(map[string]struct{}, len(paths))
	for _, p := range paths {
		set[p] = struct{}{}
	}
	return set, nil
}

func gitRestoreFromTree(gitRoot, targetTree string, paths []string) (restored []string, warnings []string, hardFail bool) {
	if len(paths) == 0 {
		return nil, nil, false
	}
	existing, err := gitTreeFileSet(gitRoot, targetTree)
	if err != nil {
		return nil, []string{fmt.Sprintf("git ls-tree failed: %v", err)}, true
	}
	var toCheckout []string
	var toDelete []string
	for _, rel := range paths {
		if _, ok := existing[rel]; ok {
			toCheckout = append(toCheckout, rel)
		} else {
			toDelete = append(toDelete, rel)
		}
	}
	for _, rel := range toDelete {
		abs := filepath.Clean(filepath.Join(gitRoot, filepath.FromSlash(rel)))
		if err := os.Remove(abs); err != nil && !os.IsNotExist(err) {
			warnings = append(warnings, fmt.Sprintf("%s: could not delete: %v", abs, err))
			hardFail = true
			continue
		}
		restored = append(restored, abs)
	}
	if len(toCheckout) > 0 {
		err := withShadowIndex(func(env []string) error {
			rt := exec.Command("git", "read-tree", targetTree)
			rt.Dir = gitRoot
			rt.Env = env
			if out, err := rt.CombinedOutput(); err != nil {
				return fmt.Errorf("git read-tree: %w: %s", err, strings.TrimSpace(string(out)))
			}
			var stdin bytes.Buffer
			for _, rel := range toCheckout {
				stdin.WriteString(rel)
				stdin.WriteByte(0)
			}
			co := exec.Command("git", "checkout-index", "-f", "--stdin", "-z")
			co.Dir = gitRoot
			co.Env = env
			co.Stdin = &stdin
			if out, err := co.CombinedOutput(); err != nil {
				return fmt.Errorf("git checkout-index: %w: %s", err, strings.TrimSpace(string(out)))
			}
			return nil
		})
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("git restore failed: %v", err))
			hardFail = true
		} else {
			for _, rel := range toCheckout {
				restored = append(restored, filepath.Clean(filepath.Join(gitRoot, filepath.FromSlash(rel))))
			}
		}
	}
	return restored, warnings, hardFail
}
