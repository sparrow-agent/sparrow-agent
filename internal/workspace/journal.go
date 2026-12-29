package workspace

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
)

type Conflict struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// PreflightCheck verifies every touched path in targetDir still matches its
// recorded baseline state and that no path escapes targetDir via symlinked
// parent directories. It never modifies files.
func PreflightCheck(targetDir string, ps *PatchSet) ([]Conflict, error) {
	if ps == nil {
		return nil, nil
	}
	var conflicts []Conflict
	for _, c := range ps.Changes {
		if _, err := safeTargetAbs(targetDir, c.Path); err != nil {
			conflicts = append(conflicts, Conflict{Path: c.Path, Reason: err.Error()})
			continue
		}
		if c.Kind == ChangeRename {
			if _, err := safeTargetAbs(targetDir, c.OldPath); err != nil {
				conflicts = append(conflicts, Conflict{Path: c.OldPath, Reason: err.Error()})
				continue
			}
			oldAbs, _ := safeTargetAbs(targetDir, c.OldPath)
			if _, err := os.Lstat(oldAbs); err != nil {
				conflicts = append(conflicts, Conflict{Path: c.OldPath, Reason: "rename source missing"})
			} else if cur, ok, err := stateFromDisk(targetDir, c.OldPath); err != nil || !ok || !matchesState(cur, c.BeforeKind, c.BeforeDig, c.BeforeMode) {
				conflicts = append(conflicts, Conflict{Path: c.OldPath, Reason: "rename source changed since baseline"})
			}
			dstAbs, _ := safeTargetAbs(targetDir, c.Path)
			if _, err := os.Lstat(dstAbs); err == nil {
				conflicts = append(conflicts, Conflict{Path: c.Path, Reason: "rename destination already exists"})
			} else if !errors.Is(err, os.ErrNotExist) {
				return nil, err
			}
			continue
		}
		abs, _ := safeTargetAbs(targetDir, c.Path)
		_, statErr := os.Lstat(abs)
		exists := statErr == nil
		if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
			return nil, statErr
		}
		if c.BeforeKind == "" { // new path in candidate
			if exists {
				conflicts = append(conflicts, Conflict{Path: c.Path, Reason: "target path already exists"})
			}
			continue
		}
		if !exists {
			conflicts = append(conflicts, Conflict{Path: c.Path, Reason: "target file was deleted since baseline"})
			continue
		}
		cur, ok, err := stateFromDisk(targetDir, c.Path)
		if err != nil || !ok || !matchesState(cur, c.BeforeKind, c.BeforeDig, c.BeforeMode) {
			conflicts = append(conflicts, Conflict{Path: c.Path, Reason: "target file was modified since baseline"})
		}
	}
	return conflicts, nil
}

// JournalRecord is a durable audit + recovery record. Each Applied entry has
// its pre-image backed up to disk (BeforeBackup relative to journalDir) and is
// recorded BEFORE its on-disk mutation (write-ahead), so a process crash mid-
// apply is recovered by restoring Applied pre-images in reverse order.
type JournalRecord struct {
	ID          string       `json:"id"`
	PatchDigest string       `json:"patch_digest"`
	BaselineID  string       `json:"baseline_id"`
	CandidateID string       `json:"candidate_id"`
	TargetDir   string       `json:"target_dir"`
	AppliedAt   time.Time    `json:"applied_at"`
	Completed   bool         `json:"completed"`
	RolledBack  bool         `json:"rolled_back,omitempty"`
	Err         string       `json:"error,omitempty"`
	Applied     []FileChange `json:"applied"`
}

// ApplyWithJournal performs conflict preflight, persists pre-image backup
// blobs, applies each change with write-ahead atomic journal updates, rolls
// back all touched files on failure, and verifies applied digests.
// It does NOT claim multi-file atomic visibility to concurrent external
// readers; it provides conflict safety, rollback and crash recovery.
func ApplyWithJournal(targetDir string, ps *PatchSet, journalDir string) (*JournalRecord, error) {
	if ps == nil || ps.IsEmpty() {
		return &JournalRecord{TargetDir: targetDir, AppliedAt: time.Now().UTC(), Completed: true}, nil
	}
	// Normalize missing digests on a copy so callers constructing PatchSets by
	// hand (rather than via DiffAgainstBaseline) still get exact verification.
	cp := *ps
	cp.Changes = append([]FileChange(nil), ps.Changes...)
	normalizeChangeDigests(cp.Changes)
	ps = &cp
	conflicts, err := PreflightCheck(targetDir, ps)
	if err != nil {
		return nil, err
	}
	if len(conflicts) > 0 {
		return nil, formatConflicts(conflicts)
	}
	if journalDir == "" {
		journalDir = filepath.Join(os.TempDir(), "sparrow-workspace-journal")
	}
	if err := os.MkdirAll(journalDir, 0o700); err != nil {
		return nil, fmt.Errorf("workspace: create journal dir: %w", err)
	}
	jid := fmt.Sprintf("j-%d-%s", time.Now().UnixNano(), safeSegmentName(ps.CandidateID))
	blobDirName := "blobs-" + jid
	blobDir := filepath.Join(journalDir, blobDirName)
	if err := os.MkdirAll(blobDir, 0o700); err != nil {
		return nil, fmt.Errorf("workspace: create backup dir: %w", err)
	}

	rec := &JournalRecord{
		ID: jid, PatchDigest: ps.Digest(), BaselineID: ps.BaselineID,
		CandidateID: ps.CandidateID, TargetDir: targetDir, AppliedAt: time.Now().UTC(),
	}
	journalPath := filepath.Join(journalDir, jid+".json")
	written := make([]FileChange, 0, len(ps.Changes))
	for i, c := range ps.Changes {
		blobName := fmt.Sprintf("%04d.before", i)
		var data []byte
		if c.BeforeKind == KindSymlink {
			data = []byte(c.BeforeLink)
		} else {
			data = c.BeforeBytes
		}
		if err := writeFileAtomic(filepath.Join(blobDir, blobName), data, 0o600); err != nil {
			return rec, fmt.Errorf("workspace: write pre-image backup for %s: %w", c.Path, err)
		}
		wc := c
		wc.BeforeBackup = filepath.ToSlash(filepath.Join(blobDirName, blobName))
		written = append(written, wc)
	}

	if err := writeFileAtomic(journalPath, marshalJournal(rec), 0o600); err != nil {
		return rec, fmt.Errorf("workspace: write initial journal: %w", err)
	}

	for i, c := range ps.Changes {
		// Write-ahead: record the intended mutation before touching targetDir.
		rec.Applied = append(rec.Applied, written[i])
		if err := writeFileAtomic(journalPath, marshalJournal(rec), 0o600); err != nil {
			// Journal failed before applying c; roll back previous entries only.
			toRollback := rec.Applied[:len(rec.Applied)-1]
			rbErr := rollbackEntries(targetDir, toRollback, journalDir)
			if rbErr == nil {
				rec.RolledBack = true
			}
			rec.Err = fmt.Errorf("journal write failed before %s: %w", c.Path, err).Error()
			_ = writeFileAtomic(journalPath, marshalJournal(rec), 0o600)
			return rec, errors.Join(fmt.Errorf("workspace: journal write before %s: %w", c.Path, err), rbErr)
		}
		if err := applyChange(targetDir, c); err != nil {
			// Roll back all recorded entries (including current pre-image, which
			// is identical to its backup).
			rbErr := rollbackEntries(targetDir, rec.Applied, journalDir)
			rec.Err = err.Error()
			if rbErr == nil {
				rec.RolledBack = true
				_ = os.RemoveAll(blobDir)
			}
			_ = writeFileAtomic(journalPath, marshalJournal(rec), 0o600)
			return rec, errors.Join(err, rbErr)
		}
	}

	// Verify applied results.
	for _, c := range ps.Changes {
		if err := verifyAppliedChange(targetDir, c); err != nil {
			rbErr := rollbackEntries(targetDir, rec.Applied, journalDir)
			rec.Err = err.Error()
			if rbErr == nil {
				rec.RolledBack = true
				_ = os.RemoveAll(blobDir)
			}
			_ = writeFileAtomic(journalPath, marshalJournal(rec), 0o600)
			return rec, errors.Join(err, rbErr)
		}
	}

	rec.Completed = true
	if err := writeFileAtomic(journalPath, marshalJournal(rec), 0o600); err != nil {
		return rec, fmt.Errorf("workspace: finalize journal: %w", err)
	}
	_ = os.RemoveAll(blobDir)
	return rec, nil
}

func normalizeChangeDigests(changes []FileChange) {
	for i := range changes {
		c := &changes[i]
		if c.AfterKind == "" && c.Kind != ChangeDelete {
			c.AfterKind = KindFile
		}
		// Legacy hand-built bundles omit modes. Use the writer's default,
		// never a wildcard that could overwrite a tightened permission.
		if c.BeforeKind == KindFile && c.BeforeMode == 0 {
			c.BeforeMode = 0644
		}
		if c.AfterKind == KindFile && c.AfterMode == 0 {
			c.AfterMode = 0644
		}
		if c.AfterDig == "" && c.Kind != ChangeDelete {
			if c.AfterKind == KindSymlink {
				s := sha256.Sum256([]byte("symlink:" + c.AfterLink))
				c.AfterDig = hex.EncodeToString(s[:])
			} else {
				s := sha256.Sum256(c.AfterBytes)
				c.AfterDig = hex.EncodeToString(s[:])
			}
		}
		if c.BeforeKind != "" && c.BeforeDig == "" {
			if c.BeforeKind == KindSymlink {
				s := sha256.Sum256([]byte("symlink:" + c.BeforeLink))
				c.BeforeDig = hex.EncodeToString(s[:])
			} else {
				s := sha256.Sum256(c.BeforeBytes)
				c.BeforeDig = hex.EncodeToString(s[:])
			}
		}
	}
}

func formatConflicts(conflicts []Conflict) error {
	const maxShow = 5
	var parts []string
	for i, c := range conflicts {
		if i >= maxShow {
			parts = append(parts, fmt.Sprintf("... and %d more", len(conflicts)-maxShow))
			break
		}
		parts = append(parts, fmt.Sprintf("%s: %s", c.Path, c.Reason))
	}
	return fmt.Errorf("workspace: patch conflict (%d): %s", len(conflicts), strings.Join(parts, "; "))
}

func verifyAppliedChange(targetDir string, c FileChange) error {
	abs, err := safeTargetAbs(targetDir, c.Path)
	if err != nil {
		return err
	}
	if c.Kind == ChangeDelete {
		if _, err := os.Lstat(abs); err == nil {
			return fmt.Errorf("workspace: verify failed: %s still exists after delete", c.Path)
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	cur, ok, err := stateFromDisk(targetDir, c.Path)
	if err != nil {
		return err
	}
	if !ok || !matchesState(cur, c.AfterKind, c.AfterDig, c.AfterMode) {
		return fmt.Errorf("workspace: verify failed: %s digest/kind/mode mismatch after apply", c.Path)
	}
	if c.AfterKind == KindSymlink && cur.LinkTarget != c.AfterLink {
		return fmt.Errorf("workspace: verify failed: %s symlink target mismatch", c.Path)
	}
	return nil
}

// ApplyPatchBundle applies a previously saved lossless PatchSet bundle with
// conflict preflight and journaled recovery.
func ApplyPatchBundle(targetDir string, ps *PatchSet, journalDir string) (*JournalRecord, error) {
	return ApplyWithJournal(targetDir, ps, journalDir)
}

// RecoverIncomplete finds unfinished (neither completed nor rolled back)
// journal records under journalDir (optionally filtered to targetDir when
// non-empty), newest first, and rolls back their pre-image backups.
func RecoverIncomplete(journalDir, targetDir string) ([]string, error) {
	entries, err := os.ReadDir(journalDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var recs []*JournalRecord
	paths := map[*JournalRecord]string{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		p := filepath.Join(journalDir, e.Name())
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var rec JournalRecord
		if err := json.Unmarshal(data, &rec); err != nil || rec.ID == "" || rec.Completed || rec.RolledBack {
			continue
		}
		if targetDir != "" && filepath.Clean(rec.TargetDir) != filepath.Clean(targetDir) {
			continue
		}
		rc := rec
		recs = append(recs, &rc)
		paths[&rc] = p
	}
	sort.Slice(recs, func(i, j int) bool { return recs[i].AppliedAt.After(recs[j].AppliedAt) })

	var restored []string
	var errs []error
	for _, rec := range recs {
		if err := rollbackEntries(rec.TargetDir, rec.Applied, journalDir); err != nil {
			errs = append(errs, fmt.Errorf("recover journal %s: %w", rec.ID, err))
			continue
		}
		rec.RolledBack = true
		rec.Err = "recovered incomplete apply"
		if err := writeFileAtomic(paths[rec], marshalJournal(rec), 0o600); err != nil {
			errs = append(errs, err)
		}
		for _, c := range rec.Applied {
			restored = append(restored, c.Path)
		}
	}
	sort.Strings(restored)
	return restored, errors.Join(errs...)
}

func rollbackEntries(root string, applied []FileChange, journalDir string) error {
	var errs []error
	for i := len(applied) - 1; i >= 0; i-- {
		c := applied[i]
		if err := restoreBeforeEntry(root, c, journalDir); err != nil {
			errs = append(errs, fmt.Errorf("rollback %s: %w", c.Path, err))
		}
	}
	return errors.Join(errs...)
}

func matchesState(cur FileState, kind FileKind, digest string, mode os.FileMode) bool {
	return cur.Kind == kind && cur.Digest == digest && (kind != KindFile || runtime.GOOS == "windows" || cur.Mode.Perm() == mode.Perm())
}

// A write-ahead entry may be untouched, applied, or already recovered.
// Never treat a directory as an absent file, or remove unexpected content.
func recoveryState(root, rel string) (FileState, error) {
	abs, err := safeTargetAbs(root, rel)
	if err != nil {
		return FileState{}, err
	}
	st, err := os.Lstat(abs)
	if errors.Is(err, os.ErrNotExist) {
		return FileState{}, nil
	}
	if err != nil {
		return FileState{}, err
	}
	if !st.Mode().IsRegular() && st.Mode()&os.ModeSymlink == 0 {
		return FileState{}, fmt.Errorf("unexpected file type at %s", rel)
	}
	return readFileState(rel, abs, st)
}

func restoreBeforeEntry(root string, c FileChange, journalDir string) error {
	dst, err := safeTargetAbs(root, c.Path)
	if err != nil {
		return err
	}
	cur, err := recoveryState(root, c.Path)
	if err != nil {
		return err
	}
	before := func(f FileState) bool { return matchesState(f, c.BeforeKind, c.BeforeDig, c.BeforeMode) }
	after := matchesState(cur, c.AfterKind, c.AfterDig, c.AfterMode)
	restore := dst
	if c.Kind == ChangeRename {
		src, err := recoveryState(root, c.OldPath)
		if err != nil {
			return err
		}
		if (cur.Kind != "" && !after) || (src.Kind != "" && !before(src)) || (src.Kind == "" && cur.Kind == "") {
			return fmt.Errorf("recovery conflict at %s -> %s", c.OldPath, c.Path)
		}
		// Rename writes the destination before removing the source. Restore
		// source first, so interrupted recovery is itself retryable.
		if before(src) {
			if cur.Kind == "" {
				return nil
			}
			return os.Remove(dst)
		}
		restore, err = safeTargetAbs(root, c.OldPath)
		if err != nil {
			return err
		}
	} else {
		if before(cur) {
			return nil
		}
		if !after {
			return fmt.Errorf("recovery conflict at %s: file changed since apply", c.Path)
		}
		if c.BeforeKind == "" {
			return os.Remove(dst)
		}
	}
	data := c.BeforeBytes
	if c.BeforeKind == KindSymlink {
		data = []byte(c.BeforeLink)
	}
	if c.BeforeBackup != "" {
		data, err = os.ReadFile(filepath.Join(journalDir, filepath.FromSlash(c.BeforeBackup)))
		if err != nil {
			return fmt.Errorf("read backup blob: %w", err)
		}
	}
	digest := sha256.Sum256(data)
	if c.BeforeKind == KindSymlink {
		digest = sha256.Sum256([]byte("symlink:" + string(data)))
	}
	if hex.EncodeToString(digest[:]) != c.BeforeDig {
		return fmt.Errorf("invalid backup for %s", c.Path)
	}
	if err := os.MkdirAll(filepath.Dir(restore), 0755); err != nil {
		return err
	}
	if c.BeforeKind == KindSymlink {
		return writeSymlinkAtomic(restore, string(data))
	}
	if err := writeRegularAtomic(restore, data, c.BeforeMode); err != nil {
		return err
	}
	if c.Kind == ChangeRename {
		return os.Remove(dst)
	}
	return nil
}

func applyChange(root string, c FileChange) error {
	dst, err := safeTargetAbs(root, c.Path)
	if err != nil {
		return err
	}
	switch c.Kind {
	case ChangeDelete:
		if err := os.Remove(dst); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	case ChangeRename:
		oldAbs, err := safeTargetAbs(root, c.OldPath)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		if err := writeRegularAtomic(dst, c.AfterBytes, c.AfterMode); err != nil {
			return err
		}
		return os.Remove(oldAbs)
	default:
		if c.AfterKind == KindSymlink {
			return writeSymlinkAtomic(dst, c.AfterLink)
		}
		return writeRegularAtomic(dst, c.AfterBytes, c.AfterMode)
	}
}

// Stage the link beside its destination so a failed replacement never
// leaves a missing path that recovery cannot distinguish from a user edit.
func writeSymlinkAtomic(dst, target string) error {
	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	staging, err := os.MkdirTemp(dir, ".sparrow-link-*")
	if err != nil {
		return err
	}
	defer os.Remove(staging)
	link := filepath.Join(staging, "link")
	if err := os.Symlink(target, link); err != nil {
		return err
	}
	defer os.Remove(link)
	return os.Rename(link, dst)
}

func writeRegularAtomic(dst string, data []byte, perm os.FileMode) error {
	if perm == 0 {
		perm = 0o644
	}
	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".sparrow-apply-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if err := tmp.Chmod(perm.Perm()); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, dst)
}

func marshalJournal(rec *JournalRecord) []byte {
	data, _ := json.MarshalIndent(rec, "", "  ")
	return append(data, '\n')
}
