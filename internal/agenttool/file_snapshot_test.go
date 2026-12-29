// Tests for the file-snapshot rewind journal: per-turn dedup of recorded paths,
// commit grouping (an untouched turn produces no restore point), and restore
// semantics — reverse replay across turns rolls a file to its oldest baseline,
// files that did not exist are deleted, and the journal is truncated to the tip.
package agenttool

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func writeFileT(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func readFileT(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
}

// A turn's first Record for a path is the baseline; later Records that turn are
// ignored, and Commit groups the turn's files into one point.
func TestRecorderRecordDedupAndCommit(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "a.txt")
	writeFileT(t, f, "v0")

	r := NewFileSnapshotRecorder()
	r.Record(f)            // baseline "v0"
	writeFileT(t, f, "v1") // model's first edit
	r.Record(f)            // second edit same turn — must be ignored
	writeFileT(t, f, "v2")

	if !r.Commit("leaf0", "edit a") {
		t.Fatal("Commit reported no restore point despite a recorded file")
	}
	// An untouched turn creates nothing.
	if r.Commit("leaf1", "no edits") {
		t.Fatal("Commit created a restore point for a turn with no records")
	}
	points := r.Points()
	if len(points) != 1 || len(points[0].Snapshots) != 1 {
		t.Fatalf("want 1 point with 1 snapshot, got %+v", points)
	}
	if got := string(points[0].Snapshots[0].Content); got != "v0" {
		t.Errorf("baseline content = %q, want v0", got)
	}
}

// Restoring rolls files back and deletes ones that did not exist before, and
// returns the pre-turn leaf id.
func TestRecorderRestore(t *testing.T) {
	dir := t.TempDir()
	existing := filepath.Join(dir, "keep.txt")
	created := filepath.Join(dir, "new.txt")
	writeFileT(t, existing, "orig")

	r := NewFileSnapshotRecorder()

	// Turn 1: edit an existing file.
	r.Record(existing)
	writeFileT(t, existing, "edited")
	r.Commit("leafA", "turn1")

	// Turn 2: create a brand-new file.
	r.Record(created)
	writeFileT(t, created, "brand new")
	r.Commit("leafB", "turn2")

	// Rewind to before turn 1 (index 0): both turns roll back.
	leaf, restored, warnings, err := r.Restore(0)
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if leaf != "leafA" {
		t.Errorf("target leaf = %q, want leafA", leaf)
	}
	if len(warnings) != 0 {
		t.Errorf("unexpected warnings: %v", warnings)
	}
	if len(restored) != 2 {
		t.Errorf("restored %d files, want 2", len(restored))
	}
	if got := readFileT(t, existing); got != "orig" {
		t.Errorf("existing file = %q, want orig", got)
	}
	if _, err := os.Stat(created); !os.IsNotExist(err) {
		t.Errorf("created file should have been deleted, stat err = %v", err)
	}
	if len(r.Points()) != 0 {
		t.Errorf("journal should be empty after restoring from index 0")
	}
}

// When a file is edited across several turns, restoring to before the earliest
// of them lands it at its oldest baseline (not an intermediate version).
func TestRecorderRestoreOldestBaselineWins(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "a.txt")
	writeFileT(t, f, "v0")

	r := NewFileSnapshotRecorder()
	r.Record(f) // baseline v0
	writeFileT(t, f, "v1")
	r.Commit("leaf0", "t1")

	r.Record(f) // baseline v1
	writeFileT(t, f, "v2")
	r.Commit("leaf1", "t2")

	// Rewind to before t2 only (index 1): file returns to v1.
	if _, _, _, err := r.Restore(1); err != nil {
		t.Fatalf("Restore(1): %v", err)
	}
	if got := readFileT(t, f); got != "v1" {
		t.Errorf("after rewind to before t2, file = %q, want v1", got)
	}
	// One point remains (t1); rewind it too → v0.
	if _, _, _, err := r.Restore(0); err != nil {
		t.Fatalf("Restore(0): %v", err)
	}
	if got := readFileT(t, f); got != "v0" {
		t.Errorf("after full rewind, file = %q, want v0", got)
	}
}

func TestRecorderRestoreOutOfRange(t *testing.T) {
	r := NewFileSnapshotRecorder()
	if _, _, _, err := r.Restore(0); err == nil {
		t.Error("Restore on empty journal should error")
	}
}

// A nil recorder is a safe no-op so tools can hold an optional handle.
func TestRecorderNilSafe(t *testing.T) {
	var r *FileSnapshotRecorder
	r.Record("/nonexistent")
	r.Reset()
	if r.Commit("x", "y") {
		t.Error("nil Commit should report no point")
	}
	if r.Points() != nil {
		t.Error("nil Points should be nil")
	}
}

func TestRecorderReset(t *testing.T) {
	dir := t.TempDir()
	f1 := filepath.Join(dir, "a.txt")
	f2 := filepath.Join(dir, "b.txt")
	writeFileT(t, f1, "v0")
	writeFileT(t, f2, "w0")

	r := NewFileSnapshotRecorder()
	r.Record(f1)
	if !r.Commit("leaf1", "edit a") {
		t.Fatal("expected committed point before Reset")
	}
	r.Record(f2) // pending, uncommitted

	r.Reset()

	if pts := r.Points(); len(pts) != 0 {
		t.Fatalf("expected 0 points after Reset, got %d", len(pts))
	}
	if r.Commit("leaf2", "should be empty") {
		t.Fatal("expected pending snapshots to be cleared by Reset")
	}
	r.Record(f1)
	if !r.Commit("leaf3", "after reset") {
		t.Fatal("expected commit after Reset to work")
	}
	if got := r.Points()[0].Seq; got != 1 {
		t.Fatalf("expected Seq reset to 1, got %d", got)
	}
}

func initTestGitRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}
	runGit("init", "-b", "main")
	runGit("config", "user.name", "Test")
	runGit("config", "user.email", "test@example.com")
	for rel, content := range files {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		writeFileT(t, full, content)
	}
	runGit("add", ".")
	runGit("commit", "-m", "init")
	return dir
}

func TestRecorderGitShadowIndexRewindAndRealIndexUntouched(t *testing.T) {
	dir := initTestGitRepo(t, map[string]string{
		"mod.txt": "v0",
		"del.txt": "keepme",
		"中文.txt":  "原文",
	})
	idxPath := filepath.Join(dir, ".git", "index")
	origIndex, err := os.ReadFile(idxPath)
	if err != nil {
		t.Fatalf("read real git index: %v", err)
	}

	r := NewFileSnapshotRecorder()
	if !r.EnableGit(dir) {
		t.Fatal("EnableGit returned false inside git repo")
	}
	var notified []string
	r.AddChangeListener(func(p string) {
		notified = append(notified, p)
	})

	// Read-only turn must not create a restore point or fire listeners.
	if bt := r.BeforeBash(); bt == "" {
		t.Fatal("BeforeBash returned empty tree")
	} else if changed := r.AfterBash(bt); len(changed) != 0 {
		t.Fatalf("expected no changes on read-only turn, got %v", changed)
	}
	if len(notified) != 0 {
		t.Fatalf("expected no listener notifications on read-only turn, got %v", notified)
	}
	if r.Commit("leaf-ro", "ls") {
		t.Fatal("read-only turn must not create a restore point")
	}

	// Turn 1: modify tracked file, create untracked file, delete tracked file, modify CJK filename.
	bt1 := r.BeforeBash()
	writeFileT(t, filepath.Join(dir, "mod.txt"), "v1")
	writeFileT(t, filepath.Join(dir, "new.txt"), "created")
	if err := os.Remove(filepath.Join(dir, "del.txt")); err != nil {
		t.Fatal(err)
	}
	writeFileT(t, filepath.Join(dir, "中文.txt"), "改动")
	changed1 := r.AfterBash(bt1)
	if len(changed1) != 4 {
		t.Fatalf("expected 4 changed paths, got %v", changed1)
	}
	if len(notified) != 4 {
		t.Fatalf("expected 4 listener notifications after turn 1, got %v", notified)
	}
	if !r.Commit("leaf-1", "turn1") {
		t.Fatal("expected restore point for turn 1")
	}
	if got := r.Points()[0].FileCount(); got != 4 {
		t.Fatalf("FileCount = %d, want 4", got)
	}

	// Turn 2: modify mod.txt again.
	bt2 := r.BeforeBash()
	writeFileT(t, filepath.Join(dir, "mod.txt"), "v2")
	_ = r.AfterBash(bt2)
	if !r.Commit("leaf-2", "turn2") {
		t.Fatal("expected restore point for turn 2")
	}

	// Rewind to before turn 2 -> mod.txt returns to v1.
	leaf2, _, warnings2, err := r.Restore(1)
	if err != nil || len(warnings2) != 0 || leaf2 != "leaf-2" {
		t.Fatalf("Restore(1): leaf=%q warnings=%v err=%v", leaf2, warnings2, err)
	}
	if got := readFileT(t, filepath.Join(dir, "mod.txt")); got != "v1" {
		t.Fatalf("mod.txt after Restore(1) = %q, want v1", got)
	}

	// Rewind to before turn 1 -> all 4 files restored cleanly.
	leaf1, _, warnings1, err := r.Restore(0)
	if err != nil || len(warnings1) != 0 || leaf1 != "leaf-1" {
		t.Fatalf("Restore(0): leaf=%q warnings=%v err=%v", leaf1, warnings1, err)
	}
	if got := readFileT(t, filepath.Join(dir, "mod.txt")); got != "v0" {
		t.Fatalf("mod.txt = %q, want v0", got)
	}
	if got := readFileT(t, filepath.Join(dir, "del.txt")); got != "keepme" {
		t.Fatalf("del.txt = %q, want keepme", got)
	}
	if got := readFileT(t, filepath.Join(dir, "中文.txt")); got != "原文" {
		t.Fatalf("中文.txt = %q, want 原文", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "new.txt")); !os.IsNotExist(err) {
		t.Fatalf("new.txt should have been deleted, stat err=%v", err)
	}

	afterIndex, err := os.ReadFile(idxPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(origIndex, afterIndex) {
		t.Fatal("real .git/index was modified by shadow-index snapshot/restore")
	}

	// Reset must clear points/pending while preserving GitRoot.
	gitRootBefore := r.GitRoot()
	r.Reset()
	if r.GitRoot() != gitRootBefore {
		t.Fatalf("Reset cleared GitRoot: got %q, want %q", r.GitRoot(), gitRootBefore)
	}
}

func TestRecorderGitRestoreSkipsExternalEdits(t *testing.T) {
	dir := initTestGitRepo(t, map[string]string{
		"a.txt":     "v0",
		"b.txt":     "b0",
		"other.txt": "o0",
	})
	r := NewFileSnapshotRecorder()
	if !r.EnableGit(dir) {
		t.Fatal("EnableGit failed")
	}
	bt := r.BeforeBash()
	writeFileT(t, filepath.Join(dir, "a.txt"), "v1")
	writeFileT(t, filepath.Join(dir, "b.txt"), "b1")
	_ = r.AfterBash(bt)
	if !r.Commit("leaf-1", "bash edit") {
		t.Fatal("expected restore point")
	}

	// Simulate external edits after the turn ended: one on a tracked path, one unrelated.
	writeFileT(t, filepath.Join(dir, "a.txt"), "external")
	writeFileT(t, filepath.Join(dir, "other.txt"), "user-edit")

	_, _, warnings, err := r.RestoreFiles(0)
	if err != nil {
		t.Fatalf("RestoreFiles: %v", err)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "changed externally") || !strings.Contains(warnings[0], "a.txt") {
		t.Fatalf("expected external-edit warning for a.txt, got %v", warnings)
	}
	if got := readFileT(t, filepath.Join(dir, "a.txt")); got != "external" {
		t.Fatalf("externally edited a.txt was overwritten: %q", got)
	}
	if got := readFileT(t, filepath.Join(dir, "other.txt")); got != "user-edit" {
		t.Fatalf("unrelated other.txt was overwritten: %q", got)
	}
	if got := readFileT(t, filepath.Join(dir, "b.txt")); got != "b0" {
		t.Fatalf("clean bash-changed b.txt should have restored to b0, got %q", got)
	}

	t.Run("intervening external edit between git turns", func(t *testing.T) {
		dir2 := initTestGitRepo(t, map[string]string{
			"a.txt": "v0",
			"b.txt": "b0",
		})
		r2 := NewFileSnapshotRecorder()
		if !r2.EnableGit(dir2) {
			t.Fatal("EnableGit failed")
		}
		// Turn 1: bash edits a.txt.
		bt1 := r2.BeforeBash()
		writeFileT(t, filepath.Join(dir2, "a.txt"), "v1")
		_ = r2.AfterBash(bt1)
		if !r2.Commit("leaf-1", "turn1") {
			t.Fatal("expected restore point 1")
		}
		// External edit between Turn 1 and Turn 2 on a.txt.
		writeFileT(t, filepath.Join(dir2, "a.txt"), "external-mid")
		// Turn 2: bash edits b.txt.
		bt2 := r2.BeforeBash()
		writeFileT(t, filepath.Join(dir2, "b.txt"), "b1")
		_ = r2.AfterBash(bt2)
		if !r2.Commit("leaf-2", "turn2") {
			t.Fatal("expected restore point 2")
		}

		_, _, warns, rerr := r2.RestoreFiles(0)
		if rerr != nil {
			t.Fatalf("RestoreFiles(0): %v", rerr)
		}
		if len(warns) != 1 || !strings.Contains(warns[0], "changed externally") || !strings.Contains(warns[0], "a.txt") {
			t.Fatalf("expected intervening external-edit warning for a.txt, got %v", warns)
		}
		if got := readFileT(t, filepath.Join(dir2, "a.txt")); got != "external-mid" {
			t.Fatalf("intervening external edit on a.txt was overwritten: %q", got)
		}
		if got := readFileT(t, filepath.Join(dir2, "b.txt")); got != "b0" {
			t.Fatalf("clean bash-changed b.txt should have restored to b0, got %q", got)
		}
	})
}

func TestRecorderMixedBashAndSnapshotContinuity(t *testing.T) {
	t.Run("bash then external edit then write warns and preserves file", func(t *testing.T) {
		dir := initTestGitRepo(t, map[string]string{"a.txt": "v0"})
		r := NewFileSnapshotRecorder()
		if !r.EnableGit(dir) {
			t.Fatal("EnableGit failed")
		}
		a := filepath.Join(dir, "a.txt")

		bt := r.BeforeBash()
		writeFileT(t, a, "v1")
		_ = r.AfterBash(bt)
		if !r.Commit("leaf-0", "bash edit") {
			t.Fatal("expected restore point 0")
		}

		// External edit breaks continuity before write/edit records E -> v2.
		writeFileT(t, a, "E")
		r.Record(a)
		writeFileT(t, a, "v2")
		if !r.Commit("leaf-1", "write edit") {
			t.Fatal("expected restore point 1")
		}

		_, _, warns, err := r.RestoreFiles(0)
		if err != nil {
			t.Fatalf("RestoreFiles(0): %v", err)
		}
		if len(warns) != 1 || !strings.Contains(warns[0], "changed externally") || !strings.Contains(warns[0], "a.txt") {
			t.Fatalf("expected changed externally warning for a.txt, got %v", warns)
		}
		if got := readFileT(t, a); got != "v2" {
			t.Fatalf("a.txt overwritten: got %q, want %q", got, "v2")
		}
	})

	t.Run("bash then external edit then write then bash warns for a and restores b", func(t *testing.T) {
		dir := initTestGitRepo(t, map[string]string{"a.txt": "v0", "b.txt": "b0"})
		r := NewFileSnapshotRecorder()
		if !r.EnableGit(dir) {
			t.Fatal("EnableGit failed")
		}
		a := filepath.Join(dir, "a.txt")
		b := filepath.Join(dir, "b.txt")

		bt0 := r.BeforeBash()
		writeFileT(t, a, "v1")
		_ = r.AfterBash(bt0)
		if !r.Commit("leaf-0", "bash a") {
			t.Fatal("expected restore point 0")
		}

		writeFileT(t, a, "E")
		r.Record(a)
		writeFileT(t, a, "v2")
		if !r.Commit("leaf-1", "write a") {
			t.Fatal("expected restore point 1")
		}

		bt2 := r.BeforeBash()
		writeFileT(t, b, "b1")
		_ = r.AfterBash(bt2)
		if !r.Commit("leaf-2", "bash b") {
			t.Fatal("expected restore point 2")
		}

		_, _, warns, err := r.RestoreFiles(0)
		if err != nil {
			t.Fatalf("RestoreFiles(0): %v", err)
		}
		if len(warns) != 1 || !strings.Contains(warns[0], "changed externally") || !strings.Contains(warns[0], "a.txt") {
			t.Fatalf("expected changed externally warning for a.txt, got %v", warns)
		}
		if got := readFileT(t, a); got != "v2" {
			t.Fatalf("a.txt overwritten: got %q, want %q", got, "v2")
		}
		if got := readFileT(t, b); got != "b0" {
			t.Fatalf("b.txt = %q, want b0", got)
		}
	})

	t.Run("bash then write then external edit then bash warns for a and restores b", func(t *testing.T) {
		dir := initTestGitRepo(t, map[string]string{"a.txt": "v0", "b.txt": "b0"})
		r := NewFileSnapshotRecorder()
		if !r.EnableGit(dir) {
			t.Fatal("EnableGit failed")
		}
		a := filepath.Join(dir, "a.txt")
		b := filepath.Join(dir, "b.txt")

		bt0 := r.BeforeBash()
		writeFileT(t, a, "v1")
		_ = r.AfterBash(bt0)
		if !r.Commit("leaf-0", "bash a") {
			t.Fatal("expected restore point 0")
		}

		r.Record(a)
		writeFileT(t, a, "v2")
		if !r.Commit("leaf-1", "write a") {
			t.Fatal("expected restore point 1")
		}

		writeFileT(t, a, "E2")

		bt2 := r.BeforeBash()
		writeFileT(t, b, "b1")
		_ = r.AfterBash(bt2)
		if !r.Commit("leaf-2", "bash b") {
			t.Fatal("expected restore point 2")
		}

		_, _, warns, err := r.RestoreFiles(0)
		if err != nil {
			t.Fatalf("RestoreFiles(0): %v", err)
		}
		if len(warns) != 1 || !strings.Contains(warns[0], "changed externally") || !strings.Contains(warns[0], "a.txt") {
			t.Fatalf("expected changed externally warning for a.txt, got %v", warns)
		}
		if got := readFileT(t, a); got != "E2" {
			t.Fatalf("a.txt overwritten: got %q, want %q", got, "E2")
		}
		if got := readFileT(t, b); got != "b0" {
			t.Fatalf("b.txt = %q, want b0", got)
		}
	})

	t.Run("clean bash then write restores to v0", func(t *testing.T) {
		dir := initTestGitRepo(t, map[string]string{"a.txt": "v0"})
		r := NewFileSnapshotRecorder()
		if !r.EnableGit(dir) {
			t.Fatal("EnableGit failed")
		}
		a := filepath.Join(dir, "a.txt")

		bt := r.BeforeBash()
		writeFileT(t, a, "v1")
		_ = r.AfterBash(bt)
		if !r.Commit("leaf-0", "bash edit") {
			t.Fatal("expected restore point 0")
		}

		r.Record(a)
		writeFileT(t, a, "v2")
		if !r.Commit("leaf-1", "write edit") {
			t.Fatal("expected restore point 1")
		}

		_, _, warns, err := r.RestoreFiles(0)
		if err != nil {
			t.Fatalf("RestoreFiles(0): %v", err)
		}
		if len(warns) != 0 {
			t.Fatalf("unexpected warnings: %v", warns)
		}
		if got := readFileT(t, a); got != "v0" {
			t.Fatalf("a.txt = %q, want v0", got)
		}
	})

	t.Run("clean bash then write then bash restores both", func(t *testing.T) {
		dir := initTestGitRepo(t, map[string]string{"a.txt": "v0", "b.txt": "b0"})
		r := NewFileSnapshotRecorder()
		if !r.EnableGit(dir) {
			t.Fatal("EnableGit failed")
		}
		a := filepath.Join(dir, "a.txt")
		b := filepath.Join(dir, "b.txt")

		bt0 := r.BeforeBash()
		writeFileT(t, a, "v1")
		_ = r.AfterBash(bt0)
		if !r.Commit("leaf-0", "bash a") {
			t.Fatal("expected restore point 0")
		}

		r.Record(a)
		writeFileT(t, a, "v2")
		if !r.Commit("leaf-1", "write a") {
			t.Fatal("expected restore point 1")
		}

		bt2 := r.BeforeBash()
		writeFileT(t, b, "b1")
		_ = r.AfterBash(bt2)
		if !r.Commit("leaf-2", "bash b") {
			t.Fatal("expected restore point 2")
		}

		_, _, warns, err := r.RestoreFiles(0)
		if err != nil {
			t.Fatalf("RestoreFiles(0): %v", err)
		}
		if len(warns) != 0 {
			t.Fatalf("unexpected warnings: %v", warns)
		}
		if got := readFileT(t, a); got != "v0" {
			t.Fatalf("a.txt = %q, want v0", got)
		}
		if got := readFileT(t, b); got != "b0" {
			t.Fatalf("b.txt = %q, want b0", got)
		}
	})

	t.Run("clean bash then same-turn write before bash restores both", func(t *testing.T) {
		dir := initTestGitRepo(t, map[string]string{"a.txt": "v0", "b.txt": "b0"})
		r := NewFileSnapshotRecorder()
		if !r.EnableGit(dir) {
			t.Fatal("EnableGit failed")
		}
		a := filepath.Join(dir, "a.txt")
		b := filepath.Join(dir, "b.txt")

		bt0 := r.BeforeBash()
		writeFileT(t, a, "v1")
		_ = r.AfterBash(bt0)
		if !r.Commit("leaf-0", "bash a") {
			t.Fatal("expected restore point 0")
		}

		// Turn 1: write/edit occurs before BeforeBash (beforeGit == true).
		r.Record(a)
		writeFileT(t, a, "v2")
		bt1 := r.BeforeBash()
		writeFileT(t, b, "b1")
		_ = r.AfterBash(bt1)
		if !r.Commit("leaf-1", "write a then bash b") {
			t.Fatal("expected restore point 1")
		}

		_, _, warns, err := r.RestoreFiles(0)
		if err != nil {
			t.Fatalf("RestoreFiles(0): %v", err)
		}
		if len(warns) != 0 {
			t.Fatalf("unexpected warnings: %v", warns)
		}
		if got := readFileT(t, a); got != "v0" {
			t.Fatalf("a.txt = %q, want v0", got)
		}
		if got := readFileT(t, b); got != "b0" {
			t.Fatalf("b.txt = %q, want b0", got)
		}
	})

	t.Run("write then bash then write with snapshot conflict preserves file", func(t *testing.T) {
		dir := initTestGitRepo(t, map[string]string{"a.txt": "v0"})
		r := NewFileSnapshotRecorder()
		if !r.EnableGit(dir) {
			t.Fatal("EnableGit failed")
		}
		a := filepath.Join(dir, "a.txt")

		// Turn 0: write a (v0 -> v1).
		r.Record(a)
		writeFileT(t, a, "v1")
		if !r.Commit("leaf-0", "write v1") {
			t.Fatal("expected restore point 0")
		}

		// Turn 1: bash a (v1 -> v2).
		bt1 := r.BeforeBash()
		writeFileT(t, a, "v2")
		_ = r.AfterBash(bt1)
		if !r.Commit("leaf-1", "bash v2") {
			t.Fatal("expected restore point 1")
		}

		// Turn 2: write a (v2 -> v3). targets["a"].conflict becomes true because v1 != v2.
		r.Record(a)
		writeFileT(t, a, "v3")
		if !r.Commit("leaf-2", "write v3") {
			t.Fatal("expected restore point 2")
		}

		_, _, warns, err := r.RestoreFiles(0)
		if err != nil {
			t.Fatalf("RestoreFiles(0): %v", err)
		}
		if len(warns) == 0 || !strings.Contains(warns[0], "changed externally") || !strings.Contains(warns[0], "a.txt") {
			t.Fatalf("expected changed externally warning for a.txt, got %v", warns)
		}
		if got := readFileT(t, a); got != "v3" {
			t.Fatalf("a.txt partially rolled back/corrupted: got %q, want %q", got, "v3")
		}
	})

	setGitConfig := func(t *testing.T, dir, key, val string) {
		t.Helper()
		cmd := exec.Command("git", "config", key, val)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git config %s %s: %v\n%s", key, val, err, string(out))
		}
	}

	t.Run("core.autocrlf=true keeps continuity and catches external edit", func(t *testing.T) {
		dir := initTestGitRepo(t, map[string]string{"a.txt": "v0\r\n", "b.txt": "b0\n"})
		setGitConfig(t, dir, "core.autocrlf", "true")
		a := filepath.Join(dir, "a.txt")
		b := filepath.Join(dir, "b.txt")
		writeFileT(t, a, "v0\r\n")

		r := NewFileSnapshotRecorder()
		if !r.EnableGit(dir) {
			t.Fatal("EnableGit failed")
		}
		bt0 := r.BeforeBash()
		writeFileT(t, a, "v1\r\n")
		_ = r.AfterBash(bt0)
		if !r.Commit("leaf-0", "bash a") {
			t.Fatal("expected restore point 0")
		}

		r.Record(a)
		writeFileT(t, a, "v2\r\n")
		if !r.Commit("leaf-1", "write a") {
			t.Fatal("expected restore point 1")
		}

		bt2 := r.BeforeBash()
		writeFileT(t, b, "b1\n")
		_ = r.AfterBash(bt2)
		if !r.Commit("leaf-2", "bash b") {
			t.Fatal("expected restore point 2")
		}

		_, _, warns, err := r.RestoreFiles(0)
		if err != nil {
			t.Fatalf("RestoreFiles(0): %v", err)
		}
		if len(warns) != 0 {
			t.Fatalf("unexpected warnings under core.autocrlf=true: %v", warns)
		}
		if got := readFileT(t, a); got != "v0\r\n" {
			t.Fatalf("a.txt = %q, want %q", got, "v0\r\n")
		}
		if got := readFileT(t, b); got != "b0\r\n" {
			t.Fatalf("b.txt = %q, want %q", got, "b0\r\n")
		}

		// External edit between bash and write must still be flagged.
		dir2 := initTestGitRepo(t, map[string]string{"a.txt": "v0\r\n"})
		setGitConfig(t, dir2, "core.autocrlf", "true")
		a2 := filepath.Join(dir2, "a.txt")
		writeFileT(t, a2, "v0\r\n")

		r2 := NewFileSnapshotRecorder()
		if !r2.EnableGit(dir2) {
			t.Fatal("EnableGit failed")
		}
		bt := r2.BeforeBash()
		writeFileT(t, a2, "v1\r\n")
		_ = r2.AfterBash(bt)
		if !r2.Commit("leaf-0", "bash a") {
			t.Fatal("expected restore point 0")
		}

		writeFileT(t, a2, "E\r\n")
		r2.Record(a2)
		writeFileT(t, a2, "v2\r\n")
		if !r2.Commit("leaf-1", "write a") {
			t.Fatal("expected restore point 1")
		}

		_, _, warns2, err := r2.RestoreFiles(0)
		if err != nil {
			t.Fatalf("RestoreFiles(0): %v", err)
		}
		if len(warns2) != 1 || !strings.Contains(warns2[0], "changed externally") || !strings.Contains(warns2[0], "a.txt") {
			t.Fatalf("expected changed externally warning under core.autocrlf=true, got %v", warns2)
		}
		if got := readFileT(t, a2); got != "v2\r\n" {
			t.Fatalf("a.txt overwritten: got %q, want %q", got, "v2\r\n")
		}
	})

	t.Run("core.autocrlf=input keeps continuity for CRLF file", func(t *testing.T) {
		dir := initTestGitRepo(t, map[string]string{"a.txt": "v0\r\n"})
		setGitConfig(t, dir, "core.autocrlf", "input")
		a := filepath.Join(dir, "a.txt")
		writeFileT(t, a, "v0\r\n")

		r := NewFileSnapshotRecorder()
		if !r.EnableGit(dir) {
			t.Fatal("EnableGit failed")
		}
		bt0 := r.BeforeBash()
		writeFileT(t, a, "v1\r\n")
		_ = r.AfterBash(bt0)
		if !r.Commit("leaf-0", "bash a") {
			t.Fatal("expected restore point 0")
		}

		r.Record(a)
		writeFileT(t, a, "v2\r\n")
		if !r.Commit("leaf-1", "write a") {
			t.Fatal("expected restore point 1")
		}

		_, _, warns, err := r.RestoreFiles(0)
		if err != nil {
			t.Fatalf("RestoreFiles(0): %v", err)
		}
		if len(warns) != 0 {
			t.Fatalf("unexpected warnings under core.autocrlf=input: %v", warns)
		}
		if got := readFileT(t, a); got != "v0\n" && got != "v0\r\n" {
			t.Fatalf("a.txt = %q, want v0", got)
		}
	})

	t.Run("core.autocrlf=input bash then write(mutate) then bash restores cleanly", func(t *testing.T) {
		dir := initTestGitRepo(t, map[string]string{"a.txt": "v0\r\n", "b.txt": "b0\n"})
		setGitConfig(t, dir, "core.autocrlf", "input")
		a := filepath.Join(dir, "a.txt")
		b := filepath.Join(dir, "b.txt")
		if real, err := evalSymlinksPreserveMissing(a); err == nil {
			a = real
		}
		writeFileT(t, a, "v0\r\n")

		r := NewFileSnapshotRecorder()
		if !r.EnableGit(dir) {
			t.Fatal("EnableGit failed")
		}
		bt0 := r.BeforeBash()
		writeFileT(t, a, "v1\r\n")
		_ = r.AfterBash(bt0)
		if !r.Commit("leaf-0", "bash a") {
			t.Fatal("expected restore point 0")
		}

		if err := r.mutate(t.Context(), a, nil, []byte("v2\r\n"), false); err != nil {
			t.Fatalf("mutate a: %v", err)
		}
		if !r.Commit("leaf-1", "write a") {
			t.Fatal("expected restore point 1")
		}

		bt2 := r.BeforeBash()
		writeFileT(t, b, "b1\n")
		_ = r.AfterBash(bt2)
		if !r.Commit("leaf-2", "bash b") {
			t.Fatal("expected restore point 2")
		}

		_, _, warns, err := r.RestoreFiles(0)
		if err != nil {
			t.Fatalf("RestoreFiles(0): %v", err)
		}
		if len(warns) != 0 {
			t.Fatalf("unexpected warnings under core.autocrlf=input bash->write->bash: %v", warns)
		}
		if got := readFileT(t, a); got != "v0\n" && got != "v0\r\n" {
			t.Fatalf("a.txt = %q, want v0", got)
		}
		if got := readFileT(t, b); got != "b0\n" {
			t.Fatalf("b.txt = %q, want b0", got)
		}
	})

	t.Run("core.autocrlf=input same-turn write(Record) before bash restores cleanly", func(t *testing.T) {
		dir := initTestGitRepo(t, map[string]string{"a.txt": "v0\r\n", "b.txt": "b0\n"})
		setGitConfig(t, dir, "core.autocrlf", "input")
		a := filepath.Join(dir, "a.txt")
		b := filepath.Join(dir, "b.txt")
		writeFileT(t, a, "v0\r\n")

		r := NewFileSnapshotRecorder()
		if !r.EnableGit(dir) {
			t.Fatal("EnableGit failed")
		}
		bt0 := r.BeforeBash()
		writeFileT(t, a, "v1\r\n")
		_ = r.AfterBash(bt0)
		if !r.Commit("leaf-0", "bash a") {
			t.Fatal("expected restore point 0")
		}

		r.Record(a)
		writeFileT(t, a, "v2\r\n")
		bt1 := r.BeforeBash()
		writeFileT(t, b, "b1\n")
		_ = r.AfterBash(bt1)
		if !r.Commit("leaf-1", "write a then bash b") {
			t.Fatal("expected restore point 1")
		}

		_, _, warns, err := r.RestoreFiles(0)
		if err != nil {
			t.Fatalf("RestoreFiles(0): %v", err)
		}
		if len(warns) != 0 {
			t.Fatalf("unexpected warnings under core.autocrlf=input same-turn write->bash: %v", warns)
		}
		if got := readFileT(t, a); got != "v0\n" && got != "v0\r\n" {
			t.Fatalf("a.txt = %q, want v0", got)
		}
		if got := readFileT(t, b); got != "b0\n" {
			t.Fatalf("b.txt = %q, want b0", got)
		}
	})

	t.Run("core.autocrlf=input external edit between write and bash still warns", func(t *testing.T) {
		dir := initTestGitRepo(t, map[string]string{"a.txt": "v0\r\n", "b.txt": "b0\n"})
		setGitConfig(t, dir, "core.autocrlf", "input")
		a := filepath.Join(dir, "a.txt")
		b := filepath.Join(dir, "b.txt")
		if real, err := evalSymlinksPreserveMissing(a); err == nil {
			a = real
		}
		writeFileT(t, a, "v0\r\n")

		r := NewFileSnapshotRecorder()
		if !r.EnableGit(dir) {
			t.Fatal("EnableGit failed")
		}
		bt0 := r.BeforeBash()
		writeFileT(t, a, "v1\r\n")
		_ = r.AfterBash(bt0)
		if !r.Commit("leaf-0", "bash a") {
			t.Fatal("expected restore point 0")
		}

		if err := r.mutate(t.Context(), a, nil, []byte("v2\r\n"), false); err != nil {
			t.Fatalf("mutate a: %v", err)
		}
		if !r.Commit("leaf-1", "write a") {
			t.Fatal("expected restore point 1")
		}

		// External edit breaks continuity before Turn 2 bash.
		writeFileT(t, a, "E2\r\n")

		bt2 := r.BeforeBash()
		writeFileT(t, b, "b1\n")
		_ = r.AfterBash(bt2)
		if !r.Commit("leaf-2", "bash b") {
			t.Fatal("expected restore point 2")
		}

		_, _, warns, err := r.RestoreFiles(0)
		if err != nil {
			t.Fatalf("RestoreFiles(0): %v", err)
		}
		if len(warns) != 1 || !strings.Contains(warns[0], "changed externally") || !strings.Contains(warns[0], "a.txt") {
			t.Fatalf("expected changed externally warning for a.txt, got %v", warns)
		}
		if got := readFileT(t, a); got != "E2\r\n" {
			t.Fatalf("a.txt overwritten: got %q, want %q", got, "E2\r\n")
		}
		if got := readFileT(t, b); got != "b0\n" {
			t.Fatalf("b.txt = %q, want b0", got)
		}
	})
}
