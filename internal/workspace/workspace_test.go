package workspace

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	base := []string{"-c", "user.name=Test", "-c", "user.email=test@example.com"}
	cmd := exec.Command("git", append(base, args...)...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func initWorkspaceRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	runGit(t, dir, "init")
	writeFile(t, filepath.Join(dir, "tracked.txt"), "base tracked\n")
	writeFile(t, filepath.Join(dir, "other.txt"), "base other\n")
	writeFile(t, filepath.Join(dir, ".env"), "TRACKED_SECRET=base\n")
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "init")
	return dir
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestBaselineDirtyTrackedAndSkippedUntracked(t *testing.T) {
	repo := initWorkspaceRepo(t)
	// Uncommitted dirty changes, including a TRACKED .env file (must be kept)
	// and an UNTRACKED .env.local (secret-named, excluded from overlay).
	writeFile(t, filepath.Join(repo, "tracked.txt"), "user dirty tracked\n")
	writeFile(t, filepath.Join(repo, ".env"), "TRACKED_SECRET=user-dirty\n")
	writeFile(t, filepath.Join(repo, ".env.local"), "SECRET=untracked\n")
	writeFile(t, filepath.Join(repo, "staged-new.txt"), "staged content\n")
	runGit(t, repo, "add", "staged-new.txt")
	writeFile(t, filepath.Join(repo, "untracked.txt"), "untracked keep\n")

	ctx := context.Background()
	base, err := CaptureBaseline(ctx, repo, BaselineOptions{})
	if err != nil {
		t.Fatal(err)
	}
	mgr := NewManager(base, filepath.Join(t.TempDir(), "wss"))
	cand, err := mgr.CreateCandidate(ctx, "test")
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Destroy(ctx, cand)

	if got := readFile(t, filepath.Join(cand.Dir, "tracked.txt")); got != "user dirty tracked\n" {
		t.Fatalf("candidate dirty tracked = %q", got)
	}
	if got := readFile(t, filepath.Join(cand.Dir, ".env")); got != "TRACKED_SECRET=user-dirty\n" {
		t.Fatalf("tracked dirty .env missing/diverged in candidate: %q", got)
	}
	if got := readFile(t, filepath.Join(cand.Dir, "staged-new.txt")); got != "staged content\n" {
		t.Fatalf("staged file not in candidate baseline: %q", got)
	}
	if got := readFile(t, filepath.Join(cand.Dir, "untracked.txt")); got != "untracked keep\n" {
		t.Fatalf("untracked file not overlaid: %q", got)
	}
	if _, err := os.Stat(filepath.Join(cand.Dir, ".env.local")); !os.IsNotExist(err) {
		t.Fatal("secret-named untracked .env.local was copied to candidate")
	}
	if len(base.Skipped) != 1 || base.Skipped[0] != ".env.local" {
		t.Fatalf("baseline skipped list = %v", base.Skipped)
	}
}

func TestCompletePatchAndExplicitConflictSafeApply(t *testing.T) {
	repo := initWorkspaceRepo(t)
	// Pre-existing dirty file untouched by candidate must never be in patch.
	writeFile(t, filepath.Join(repo, "other.txt"), "user pre-existing dirty other\n")
	runGit(t, repo, "add", "tracked.txt") // keep tracked baseline clean

	ctx := context.Background()
	base, err := CaptureBaseline(ctx, repo, BaselineOptions{})
	if err != nil {
		t.Fatal(err)
	}
	mgr := NewManager(base, filepath.Join(t.TempDir(), "wss"))
	cand, err := mgr.CreateCandidate(ctx, "delta")
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Destroy(ctx, cand)

	// Make a range of changes in candidate only.
	writeFile(t, filepath.Join(cand.Dir, "tracked.txt"), "candidate modified tracked\n")
	writeFile(t, filepath.Join(cand.Dir, "brand-new.txt"), "new file\n")
	if err := os.Remove(filepath.Join(cand.Dir, "other.txt")); err != nil {
		// other.txt had baseline dirty overlay; also remove baseline entry? Keep deletion test on another clean file:
		t.Fatal(err)
	}
	// Deleting a dirty-overlaid file removes baseline overlay file -> Delete vs baseline.
	writeFile(t, filepath.Join(cand.Dir, "exec.sh"), "#!/bin/sh\necho hi\n")
	if err := os.Chmod(filepath.Join(cand.Dir, "exec.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(cand.Dir, "renamed-to.txt"), "base tracked\n")
	// Rename from another clean file: add a clean tracked pair.
	ps, snapID, err := mgr.FreezeCandidate(ctx, cand)
	if err != nil {
		t.Fatal(err)
	}
	if snapID == "" || ps.IsEmpty() {
		t.Fatal("expected non-empty patch with snapshot ID")
	}
	preview := FormatPatch(ps)
	if !strings.Contains(preview, "brand-new.txt") || !strings.Contains(preview, "tracked.txt") {
		t.Fatalf("patch preview missing entries:\n%s", preview)
	}
	// Original repo must still be untouched by candidate modifications so far.
	if got := readFile(t, filepath.Join(repo, "tracked.txt")); got != "base tracked\n" {
		t.Fatalf("original tracked.txt changed before apply: %q", got)
	}
	if _, err := os.Stat(filepath.Join(repo, "brand-new.txt")); !os.IsNotExist(err) {
		t.Fatal("new file appeared in original before apply")
	}

	// Other pre-existing dirty file (modified in baseline, NOT modified by
	// candidate) must NOT be part of the patch.
	for _, ch := range ps.Changes {
		if ch.Path == "other.txt" {
			// We deleted other.txt in candidate above, so it IS a candidate change;
			// assert BeforeBytes equals baseline dirty content rather than HEAD.
			if string(ch.BeforeBytes) != "user pre-existing dirty other\n" {
				t.Fatalf("diff was computed against HEAD instead of baseline: %+v", ch)
			}
		}
	}

	journalDir := filepath.Join(t.TempDir(), "journal")
	rec, err := ApplyWithJournal(repo, ps, journalDir)
	if err != nil {
		t.Fatalf("ApplyWithJournal: %v (rec=%+v)", err, rec)
	}
	if !rec.Completed || rec.PatchDigest != ps.Digest() {
		t.Fatalf("journal record = %+v", rec)
	}
	if got := readFile(t, filepath.Join(repo, "tracked.txt")); got != "candidate modified tracked\n" {
		t.Fatalf("applied tracked content = %q", got)
	}
	if got := readFile(t, filepath.Join(repo, "brand-new.txt")); got != "new file\n" {
		t.Fatalf("applied new file content = %q", got)
	}
	// Verify executable mode preserved on Unix.
	if info, err := os.Stat(filepath.Join(repo, "exec.sh")); err != nil || info.Mode().Perm()&0o100 == 0 {
		t.Fatalf("executable bit not applied: %v %v", info, err)
	}
}

func TestPreflightConflictNeverOverwritesExternalEdits(t *testing.T) {
	repo := initWorkspaceRepo(t)
	ctx := context.Background()
	base, _ := CaptureBaseline(ctx, repo, BaselineOptions{})
	mgr := NewManager(base, filepath.Join(t.TempDir(), "wss"))
	cand, err := mgr.CreateCandidate(ctx, "conflict")
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Destroy(ctx, cand)

	writeFile(t, filepath.Join(cand.Dir, "tracked.txt"), "candidate version\n")
	writeFile(t, filepath.Join(cand.Dir, "new-from-cand.txt"), "candidate new\n")
	ps, _, err := mgr.FreezeCandidate(ctx, cand)
	if err != nil {
		t.Fatal(err)
	}

	// External user edit after baseline on the same target path.
	writeFile(t, filepath.Join(repo, "tracked.txt"), "EXTERNAL USER EDIT\n")
	journalDir := filepath.Join(t.TempDir(), "journal")
	_, err = ApplyWithJournal(repo, ps, journalDir)
	if err == nil || !strings.Contains(err.Error(), "conflict") {
		t.Fatalf("expected conflict error, got %v", err)
	}
	if got := readFile(t, filepath.Join(repo, "tracked.txt")); got != "EXTERNAL USER EDIT\n" {
		t.Fatalf("external edit overwritten: %q", got)
	}
	if _, err := os.Stat(filepath.Join(repo, "new-from-cand.txt")); !os.IsNotExist(err) {
		t.Fatal("non-conflicting file applied despite overall conflict abort")
	}
}

func TestMidApplyFailureRollsBackViaBackups(t *testing.T) {
	repo := initWorkspaceRepo(t)
	journalDir := t.TempDir()
	ps := &PatchSet{
		BaselineID: "b1", CandidateID: "c1",
		Changes: []FileChange{
			{
				Kind: ChangeModify, Path: "tracked.txt",
				BeforeKind: KindFile, AfterKind: KindFile, BeforeMode: 0o644, AfterMode: 0o644,
				BeforeBytes: []byte("base tracked\n"), AfterBytes: []byte("modified in step 1\n"),
			},
			{
				// Valid symlink target fails OS syscall because NUL is embedded.
				Kind: ChangeSymlink, Path: "bad-symlink",
				AfterKind: KindSymlink, AfterMode: 0o777, AfterLink: "bad\x00target",
			},
		},
	}
	// Populate BeforeDig values matching actual baseline for preflight.
	before := readFile(t, filepath.Join(repo, "tracked.txt"))
	sum := sha256.Sum256([]byte(before))
	ps.Changes[0].BeforeDig = hex.EncodeToString(sum[:])

	_, err := ApplyWithJournal(repo, ps, journalDir)
	if err == nil {
		t.Fatal("expected apply failure on invalid symlink target")
	}
	if got := readFile(t, filepath.Join(repo, "tracked.txt")); got != "base tracked\n" {
		t.Fatalf("partial apply step 1 not rolled back: %q", got)
	}
	// Rollback completed -> blobs cleaned up, journal marked RolledBack.
	entries, _ := os.ReadDir(journalDir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "blobs-") {
			t.Fatalf("backup blob dir not cleaned after successful rollback: %s", e.Name())
		}
	}
}

func TestRecoverIncompleteAfterSimulatedCrash(t *testing.T) {
	repo := initWorkspaceRepo(t)
	journalDir := t.TempDir()
	blobDir := filepath.Join(journalDir, "blobs-j-crash")
	if err := os.MkdirAll(blobDir, 0o700); err != nil {
		t.Fatal(err)
	}
	// Pre-image backup on disk holds original content.
	blobRel := filepath.ToSlash(filepath.Join("blobs-j-crash", "0000.before"))
	writeFile(t, filepath.Join(journalDir, blobRel), "base tracked\n")

	rec := JournalRecord{
		ID: "j-crash", PatchDigest: "patch-x", BaselineID: "b", CandidateID: "c",
		TargetDir: repo, AppliedAt: time.Now().UTC().Add(-time.Minute),
		Completed: false,
		Applied: []FileChange{{
			Kind: ChangeModify, Path: "tracked.txt", BeforeKind: KindFile,
			BeforeMode: 0o644, BeforeBackup: blobRel, BeforeBytes: []byte("base tracked\n"), AfterKind: KindFile, AfterMode: 0644, AfterBytes: []byte("HALF APPLIED AFTER CRASH\n"),
		}},
	}
	normalizeChangeDigests(rec.Applied)
	writeFile(t, filepath.Join(journalDir, "j-crash.json"), string(marshalJournal(&rec)))
	// Simulate process crash leaving file half-applied.
	writeFile(t, filepath.Join(repo, "tracked.txt"), "HALF APPLIED AFTER CRASH\n")

	restored, err := RecoverIncomplete(journalDir, repo)
	if err != nil {
		t.Fatalf("RecoverIncomplete: %v", err)
	}
	if len(restored) != 1 || restored[0] != "tracked.txt" {
		t.Fatalf("restored list = %v", restored)
	}
	if got := readFile(t, filepath.Join(repo, "tracked.txt")); got != "base tracked\n" {
		t.Fatalf("crash recovery did not restore pre-image from blob: %q", got)
	}
	// Second run is a no-op (record marked rolled_back).
	restored2, err := RecoverIncomplete(journalDir, repo)
	if err != nil || len(restored2) != 0 {
		t.Fatalf("second recover = %v, %v", restored2, err)
	}
}

func TestPatchBundleRoundTripAndSymlinkParentEscapeGuard(t *testing.T) {
	repo := initWorkspaceRepo(t)
	ctx := context.Background()
	base, _ := CaptureBaseline(ctx, repo, BaselineOptions{})
	mgr := NewManager(base, filepath.Join(t.TempDir(), "wss"))
	cand, err := mgr.CreateCandidate(ctx, "bundle")
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Destroy(ctx, cand)

	writeFile(t, filepath.Join(cand.Dir, "tracked.txt"), "bundle modified\n")
	ps, _, err := mgr.FreezeCandidate(ctx, cand)
	if err != nil {
		t.Fatal(err)
	}
	bundlePath, err := SavePatchBundle(filepath.Join(t.TempDir(), "bundles"), ps)
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadPatchBundle(bundlePath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ApplyPatchBundle(repo, loaded, t.TempDir()); err != nil {
		t.Fatalf("apply loaded bundle: %v", err)
	}
	if got := readFile(t, filepath.Join(repo, "tracked.txt")); got != "bundle modified\n" {
		t.Fatalf("roundtrip apply content = %q", got)
	}

	// Path traversal and symlinked parent escapes are rejected by PreflightCheck.
	outside := t.TempDir()
	link := filepath.Join(repo, "escape-link")
	_ = os.Symlink(outside, link)
	badPS := &PatchSet{Changes: []FileChange{{
		Kind: ChangeAdd, Path: "escape-link/evil.txt", AfterKind: KindFile, AfterBytes: []byte("evil"),
	}}}
	conflicts, err := PreflightCheck(repo, badPS)
	if err != nil {
		t.Fatal(err)
	}
	if len(conflicts) == 0 {
		t.Fatal("expected conflict for symlinked parent escaping target root")
	}
	if _, err := os.Stat(filepath.Join(outside, "evil.txt")); !os.IsNotExist(err) {
		t.Fatal("write escaped target root via parent symlink")
	}
}

func TestResetCandidateRestoresBaselineInPlace(t *testing.T) {
	repo := initWorkspaceRepo(t)
	ctx := context.Background()
	base, _ := CaptureBaseline(ctx, repo, BaselineOptions{})
	mgr := NewManager(base, filepath.Join(t.TempDir(), "wss"))
	cand, err := mgr.CreateCandidate(ctx, "reset")
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Destroy(ctx, cand)
	oldDir := cand.Dir
	writeFile(t, filepath.Join(cand.Dir, "tracked.txt"), "temporary mess\n")
	writeFile(t, filepath.Join(cand.Dir, "extra.tmp"), "temp\n")
	if err := mgr.ResetCandidate(ctx, cand); err != nil {
		t.Fatal(err)
	}
	if cand.Dir != oldDir {
		t.Fatal("ResetCandidate changed candidate directory path")
	}
	if got := readFile(t, filepath.Join(cand.Dir, "tracked.txt")); got != "base tracked\n" {
		t.Fatalf("reset did not restore baseline content: %q", got)
	}
	if _, err := os.Stat(filepath.Join(cand.Dir, "extra.tmp")); !os.IsNotExist(err) {
		t.Fatal("reset left extra file in candidate")
	}
}

func TestRenamePatchPairingAndApply(t *testing.T) {
	repo := initWorkspaceRepo(t)
	writeFile(t, filepath.Join(repo, "old-name.txt"), "rename content\n")
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "add rename source")

	ctx := context.Background()
	base, err := CaptureBaseline(ctx, repo, BaselineOptions{})
	if err != nil {
		t.Fatal(err)
	}
	mgr := NewManager(base, filepath.Join(t.TempDir(), "wss"))
	cand, err := mgr.CreateCandidate(ctx, "ren")
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Destroy(ctx, cand)
	if err := os.Rename(filepath.Join(cand.Dir, "old-name.txt"), filepath.Join(cand.Dir, "new-name.txt")); err != nil {
		t.Fatal(err)
	}
	ps, _, err := mgr.FreezeCandidate(ctx, cand)
	if err != nil {
		t.Fatal(err)
	}
	if len(ps.Changes) != 1 || ps.Changes[0].Kind != ChangeRename || ps.Changes[0].OldPath != "old-name.txt" || ps.Changes[0].Path != "new-name.txt" {
		t.Fatalf("expected single ChangeRename, got %+v", ps.Changes)
	}
	if _, err := ApplyWithJournal(repo, ps, t.TempDir()); err != nil {
		t.Fatalf("apply rename: %v", err)
	}
	if _, err := os.Stat(filepath.Join(repo, "old-name.txt")); !os.IsNotExist(err) {
		t.Fatal("old path still present after rename apply")
	}
	if got := readFile(t, filepath.Join(repo, "new-name.txt")); got != "rename content\n" {
		t.Fatalf("rename target content = %q", got)
	}
}

func TestAddedSymlinkRollbackRemovesPath(t *testing.T) {
	repo := initWorkspaceRepo(t)
	journalDir := t.TempDir()
	target := "link-target"
	sumBytes := sha256.Sum256([]byte("symlink:" + target))
	afterDig := hex.EncodeToString(sumBytes[:])
	before := readFile(t, filepath.Join(repo, "tracked.txt"))
	bsum := sha256.Sum256([]byte(before))
	ps := &PatchSet{
		BaselineID: "b", CandidateID: "c",
		Changes: []FileChange{
			{Kind: ChangeModify, Path: "tracked.txt", BeforeKind: KindFile, AfterKind: KindFile, BeforeMode: 0o644, AfterMode: 0o644, BeforeDig: hex.EncodeToString(bsum[:]), BeforeBytes: []byte(before), AfterBytes: []byte("mod\n")},
			{Kind: ChangeSymlink, Path: "new-sym", AfterKind: KindSymlink, AfterMode: 0o777, AfterLink: target, AfterDig: afterDig},
			{Kind: ChangeSymlink, Path: "bad-sym", AfterKind: KindSymlink, AfterLink: "x\x00y"},
		},
	}
	// Preflight for bad-sym passes; apply fails at bad-sym after tracked.txt and new-sym succeeded.
	if _, err := ApplyWithJournal(repo, ps, journalDir); err == nil {
		t.Fatal("expected failure on bad-sym")
	}
	if _, err := os.Lstat(filepath.Join(repo, "new-sym")); !os.IsNotExist(err) {
		t.Fatalf("rolled-back added symlink left a file behind (want removed): err=%v", err)
	}
	if got := readFile(t, filepath.Join(repo, "tracked.txt")); got != before {
		t.Fatalf("tracked.txt not rolled back: %q", got)
	}
}

func TestRecoveryPreservesUnexpectedDirectory(t *testing.T) {
	root := t.TempDir()
	j := t.TempDir()
	rec := JournalRecord{ID: "j", TargetDir: root, Applied: []FileChange{{Path: "output", Kind: ChangeAdd, AfterKind: KindFile, AfterBytes: []byte("generated")}}}
	normalizeChangeDigests(rec.Applied)
	writeFile(t, filepath.Join(j, "j.json"), string(marshalJournal(&rec)))
	p := filepath.Join(root, "output", "manual.txt")
	writeFile(t, p, "manual work")
	if _, err := RecoverIncomplete(j, root); err == nil {
		t.Fatal("expected recovery conflict")
	}
	if _, err := os.Stat(p); os.IsNotExist(err) {
		t.Error("post-crash manual work removed")
	}
}

func TestRecoverRenameAndModifyConflicts(t *testing.T) {
	for _, tc := range []struct {
		name, source, destination string
		conflict                  bool
	}{
		{"before", "original", "", false}, {"partial", "original", "original", false}, {"after", "", "original", false},
		{"edited source", "manual", "original", true}, {"edited destination", "", "manual", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			src, dst := filepath.Join(root, "old"), filepath.Join(root, "new")
			if tc.source != "" {
				writeFile(t, src, tc.source)
			}
			if tc.destination != "" {
				writeFile(t, dst, tc.destination)
			}
			changes := []FileChange{{Kind: ChangeRename, OldPath: "old", Path: "new", BeforeKind: KindFile, AfterKind: KindFile, BeforeMode: 0644, AfterMode: 0644, BeforeBytes: []byte("original"), AfterBytes: []byte("original")}}
			normalizeChangeDigests(changes)
			err := rollbackEntries(root, changes, t.TempDir())
			if (err != nil) != tc.conflict {
				t.Fatalf("error: %v", err)
			}
			if tc.conflict {
				if readFile(t, dst) != tc.destination {
					t.Fatal("destination overwritten")
				}
				if tc.source != "" && readFile(t, src) != tc.source {
					t.Fatal("source overwritten")
				}
				return
			}
			if readFile(t, src) != "original" {
				t.Fatal("original not restored")
			}
			if _, err := os.Stat(dst); !os.IsNotExist(err) {
				t.Fatal("destination remains")
			}
			changes[0].Kind = ChangeModify
			changes[0].Path = "old"
			writeFile(t, src, "manual")
			if rollbackEntries(root, changes, t.TempDir()) == nil || readFile(t, src) != "manual" {
				t.Fatal("external edit lost")
			}
		})
	}
}

func TestCommittedPathsUseFinalDiskState(t *testing.T) {
	root := initWorkspaceRepo(t)
	ctx := t.Context()
	base, err := CaptureBaseline(ctx, root, BaselineOptions{})
	if err != nil {
		t.Fatal(err)
	}
	runGit(t, root, "mv", "tracked.txt", "moved.txt")
	runGit(t, root, "rm", "other.txt")
	writeFile(t, filepath.Join(root, "new.txt"), "committed")
	runGit(t, root, "add", "new.txt")
	runGit(t, root, "commit", "-m", "changes")
	writeFile(t, filepath.Join(root, "new.txt"), "edited")
	ps, err := DiffAgainstBaseline(ctx, base, root, "test")
	if err != nil {
		t.Fatal(err)
	}
	if len(ps.Changes) != 3 || ps.Changes[0].Kind != ChangeRename || ps.Changes[0].OldPath != "tracked.txt" || string(ps.Changes[1].AfterBytes) != "edited" || ps.Changes[2].Kind != ChangeDelete {
		t.Fatalf("unexpected changes: %+v", ps.Changes)
	}
}
