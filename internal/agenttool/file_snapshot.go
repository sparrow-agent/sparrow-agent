// This file implements FileSnapshotRecorder, the edit-rewind journal backing the
// /rewind command. The mutation seam captures pre-write bytes and only
// journals completed changes. Commit groups snapshots from the current turn
// into a RestorePoint tagged with the conversation leaf that preceded the turn.
// Restore replays a suffix of the restore points in reverse to roll the working
// tree back to an earlier state, mirroring Claude Code's Esc-Esc rewind. The
// journal is in-memory and scoped to the running session; only sparrow's own
// write/edit tools are captured (arbitrary bash edits are not).
package agenttool

import (
	"fmt"
	"os"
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
	conflict      bool
}

// RestorePoint is one turn's worth of file snapshots plus the conversation leaf
// that preceded the turn. Rewinding to it restores every file to its Snapshots
// state and moves the active conversation leaf back to LeafID.
type RestorePoint struct {
	Seq       int
	Time      time.Time
	LeafID    string
	Label     string
	Snapshots []fileSnapshot
}

// FileSnapshotRecorder captures prior file content before write/edit mutations
// and groups it into per-turn RestorePoints. Its methods are safe for concurrent
// use so parallel tool calls within a turn can record without racing.
type FileSnapshotRecorder struct {
	mu sync.Mutex
	// OnChange is optional, set before use. It receives the canonical path
	// after successful mutations and restores, outside the journal lock.
	OnChange  func(string)
	listeners []func(string)
	epoch     uint64
	versions  map[string]*observation
	pending   map[string]fileSnapshot // absolute path -> first snapshot this turn
	order     []string                // first-touch order within the turn
	points    []RestorePoint
	nextSeq   int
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

// Commit closes the current turn: if any files were recorded it appends a
// RestorePoint tagged with leafID (the conversation leaf before the turn) and
// label (a short description, e.g. the user prompt), then clears the pending
// buffer. A turn that mutated no files creates no restore point. It reports
// whether a restore point was created.
func (r *FileSnapshotRecorder) Commit(leafID, label string) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.order) == 0 {
		return false
	}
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
		}
		snaps = append(snaps, s)
	}
	r.points = append(r.points, RestorePoint{
		Seq:       r.nextSeq,
		Time:      time.Now().UTC(),
		LeafID:    leafID,
		Label:     label,
		Snapshots: snaps,
	})
	r.nextSeq++
	r.pending = map[string]fileSnapshot{}
	r.order = nil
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
	// Keep the earliest baseline and latest expected contents. Refuse to
	// traverse an intervening external edit, even after a subsequent re-read.
	targets := map[string]fileSnapshot{}
	latest := map[string]*fileSnapshot{}
	var paths []string
	for _, point := range r.points[idx:] {
		for i, s := range point.Snapshots {
			latest[s.Path] = &point.Snapshots[i]
			if first, ok := targets[s.Path]; ok {
				first.conflict = first.conflict || s.conflict || first.after != s.before
				first.after = s.after
				targets[s.Path] = first
			} else {
				targets[s.Path] = s
				paths = append(paths, s.Path)
			}
		}
	}
	for _, p := range paths {
		s := targets[p]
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
// counter, ready for a fresh or resumed session. A nil recorder is a no-op.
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
