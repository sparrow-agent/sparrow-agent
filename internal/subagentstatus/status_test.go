package subagentstatus

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestTrackerSessionIsolationAndClose(t *testing.T) {
	home := t.TempDir()
	t.Setenv("SPARROW_HOME", home)
	now := time.Unix(1000, 0)
	tr := NewWithOptions(Options{Session: "sess-a", Dir: "/work", PID: os.Getpid(), Now: func() time.Time { return now }})
	dir := filepath.Join(home, "subagents")
	if filepath.Dir(tr.Path()) != dir {
		t.Fatalf("tracker path = %q, want under %q", tr.Path(), dir)
	}
	tr.Start("id1", "task", "line1\nline2")
	tr.SetModel("id1", "m1")
	tr.Update("id1", "Reading", 42)
	pathA := tr.Path()

	if _, err := os.Stat(pathA); err != nil {
		t.Fatalf("snapshot not written: %v", err)
	}
	if runtime.GOOS != "windows" {
		if info, err := os.Stat(pathA); err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("snapshot file perm not 0600: %v %v", info, err)
		}
		if info, err := os.Stat(dir); err != nil || info.Mode().Perm() != 0o700 {
			t.Fatalf("snapshot dir perm not 0700: %v %v", info, err)
		}
	}

	trB := Rebind(tr, "sess-b", "/work")
	if trB == tr {
		t.Fatal("Rebind on different session returned same tracker")
	}
	if _, err := os.Stat(pathA); !os.IsNotExist(err) {
		t.Fatalf("old session snapshot file not removed on Rebind: %v", err)
	}
	if trB.Path() == pathA {
		t.Fatal("snapshot path did not change with session")
	}
	if got := trB.Snapshot().Subagents; len(got) != 0 {
		t.Fatalf("old session rows leaked after Rebind: %+v", got)
	}
	// Late updates from the previous session's tracker must never write again.
	tr.Update("id1", "late-old", 99)
	if _, err := os.Stat(pathA); !os.IsNotExist(err) {
		t.Fatal("closed old tracker recreated old session file")
	}
	tr = trB
	tr.Start("id2", "task", "new session task")
	tr.Finish("id2", false)

	// Closed tracker never recreates its file on late updates.
	tr.Close()
	tr.Update("id2", "late", 1)
	tr.Start("id3", "task", "late")
	if _, err := os.Stat(tr.Path()); !os.IsNotExist(err) {
		t.Fatalf("tracker file recreated after Close: %v", err)
	}
}

func TestLoadDirPrunesDeadProcessesAndFilters(t *testing.T) {
	dir := t.TempDir()
	live := Snapshot{Version: 1, PID: os.Getpid(), Session: "live-s", Pane: "p1", Updated: 100, Subagents: []Subagent{{ID: "a", State: StateRunning}}}
	dead := Snapshot{Version: 1, PID: 99999991, Session: "dead-s", Updated: 200, Subagents: []Subagent{{ID: "b", State: StateRunning}}}
	for name, s := range map[string]Snapshot{"live.json": live, "dead.json": dead} {
		b, _ := json.Marshal(s)
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	snaps, err := loadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(snaps) != 1 || snaps[0].Session != "live-s" {
		t.Fatalf("loadDir = %+v", snaps)
	}
	if _, err := os.Stat(filepath.Join(dir, "dead.json")); !os.IsNotExist(err) {
		t.Fatal("dead process snapshot file not pruned")
	}
}

func TestTrackerPrunesOldestFinished(t *testing.T) {
	tr := NewWithOptions(Options{Path: filepath.Join(t.TempDir(), "s.json"), Session: "s"})
	for i := 0; i < MaxSubagents+3; i++ {
		id := string(rune('a' + i))
		tr.Start(id, "task", id)
		tr.Finish(id, false)
	}
	if got := len(tr.Snapshot().Subagents); got != MaxSubagents {
		t.Fatalf("subs count = %d, want %d", got, MaxSubagents)
	}
}
