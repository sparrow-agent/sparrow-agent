package agenttool

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFileToolsShareVersions(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "note")
	writeFileT(t, p, "one")
	snap := NewFileSnapshotRecorder()
	var changes []string
	snap.OnChange = func(p string) { changes = append(changes, p); snap.Points() }
	r := &ReadTool{Root: dir, Snap: snap}
	w := &WriteTool{Root: dir, Snap: snap}
	e := &EditTool{Root: dir, Snap: snap}
	read := func() {
		t.Helper()
		if res, _ := runRead(t, r, map[string]any{"path": "note"}); res.IsError {
			t.Fatal(res)
		}
	}
	read()
	info, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	writeFileT(t, p, "two")
	if err := os.Chtimes(p, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	wa := map[string]any{"path": "note", "content": "three"}
	ea := map[string]any{"path": "note", "old_string": "t", "new_string": "T"}
	for _, res := range []string{resultText(runWrite(t, w, wa)), resultText(runEdit(t, e, ea))} {
		if !strings.Contains(res, "changed externally") {
			t.Fatal(res)
		}
	}
	if snap.Commit("", "failed") || readFileT(t, p) != "two" {
		t.Fatal("failed mutation recorded or changed disk")
	}
	read()
	if runWrite(t, w, wa).IsError || runEdit(t, e, ea).IsError || readFileT(t, p) != "Three" {
		t.Fatal("own changes blocked")
	}
	snap.Commit("", "ok")
	if _, _, warnings, err := snap.Restore(0); err != nil || len(warnings) > 0 || readFileT(t, p) != "two" {
		t.Fatal(err, warnings)
	}
	if runWrite(t, w, wa).IsError {
		t.Fatal("rewind did not update version")
	}
	if len(changes) != 4 {
		t.Fatal(changes)
	}
}

func TestRewindRefusesReplacedParent(t *testing.T) {
	dir, other := t.TempDir(), t.TempDir()
	snap := NewFileSnapshotRecorder()
	if runWrite(t, &WriteTool{Root: dir, Snap: snap}, map[string]any{"path": "sub/note", "content": "same"}).IsError {
		t.Fatal("write")
	}
	snap.Commit("", "create")
	writeFileT(t, filepath.Join(other, "note"), "same")
	if err := os.Rename(filepath.Join(dir, "sub"), filepath.Join(dir, "old")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, filepath.Join(dir, "sub")); err != nil {
		t.Skip(err)
	}
	if _, _, warnings, err := snap.Restore(0); err != nil || len(warnings) != 1 || readFileT(t, filepath.Join(other, "note")) != "same" {
		t.Fatal(err, warnings)
	}
}

func TestOversizedSnapshotAndExternalCreation(t *testing.T) {
	dir := t.TempDir()
	snap := NewFileSnapshotRecorder()
	r := &ReadTool{Root: dir, Snap: snap}
	w := &WriteTool{Root: dir, Snap: snap}
	args := map[string]any{"path": "note", "content": "new"}
	runRead(t, r, map[string]any{"path": "note"})
	p := filepath.Join(dir, "note")
	writeFileT(t, p, "external\nsecond\n")
	if !runWrite(t, w, args).IsError || readFileT(t, p) != "external\nsecond\n" {
		t.Fatal("clobbered externally created file")
	}
	if err := os.Truncate(p, snapshotMaxBytes+1); err != nil {
		t.Fatal(err)
	}
	if res, _ := runRead(t, r, map[string]any{"path": "note", "limit": 1}); res.IsError {
		t.Fatal(res)
	}
	if err := os.Truncate(p, snapshotMaxBytes+2); err != nil {
		t.Fatal(err)
	}
	if !runWrite(t, w, args).IsError {
		t.Fatal("changed oversized file overwritten")
	}
	// Fresh recorder simulates a new session, with no previous observation.
	snap.Reset()
	if runWrite(t, w, args).IsError || !snap.Commit("", "overwrite") {
		t.Fatal("could not write")
	}
	if _, _, warn, err := snap.Restore(0); err != nil || len(warn) != 1 || !strings.Contains(warn[0], "too large") || readFileT(t, p) != "new" || len(snap.Points()) != 1 {
		t.Fatal(warn, err)
	}
}

func TestLateReadCannotReplaceNewerObservation(t *testing.T) {
	snap := NewFileSnapshotRecorder()
	earlier := snap.beginRead("note")
	later := snap.beginRead("note")
	other := snap.beginRead("other")
	old := observation{version: versionOf([]byte("old"))}
	next := observation{version: versionOf([]byte("new"))}
	if !later(next) || earlier(old) || !other(old) {
		t.Fatal("crossed observations")
	}
	a, b := snap.beginRead("note"), snap.beginRead("note")
	if !a(next) || !b(next) {
		t.Fatal("parallel reads of same contents should succeed")
	}
	stale := snap.beginRead("absent")
	snap.Reset()
	if stale(old) {
		t.Fatal("read from previous session published")
	}
}

func TestPartialRestoreThenEditKeepsHistory(t *testing.T) {
	dir := t.TempDir()
	snap := NewFileSnapshotRecorder()
	w := &WriteTool{Root: dir, Snap: snap}
	write := func(path, content string) {
		t.Helper()
		if res := runWrite(t, w, map[string]any{"path": path, "content": content}); res.IsError {
			t.Fatal(res)
		}
	}
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	writeFileT(t, a, "original")
	write("a", "one")
	write("b", "created")
	snap.Commit("", "first")
	write("a", "two")
	snap.Commit("leaf", "second")
	writeFileT(t, b, "external")
	if _, _, warn, err := snap.Restore(0); err != nil || len(warn) != 1 || readFileT(t, a) != "original" {
		t.Fatal(warn, err)
	}
	write("a", "three")
	snap.Commit("next", "third")
	if _, _, warn, err := snap.Restore(0); err != nil || len(warn) != 1 || readFileT(t, a) != "original" || readFileT(t, b) != "external" {
		t.Fatal(warn, err)
	}
}
