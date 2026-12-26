// Tests for the /rewind command wiring: listing restore points and restoring
// files + conversation. The file-snapshot journal itself is tested in
// agenttool; here we exercise runRewind's REPL-level behavior over a replDeps.
package repl

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
)

// /rewind with no argument lists the committed restore points.
func TestREPLRewindListsPoints(t *testing.T) {
	p := &replProvider{reply: "hi"}
	deps, _ := newTestDeps(t, p)
	deps.snap = agenttool.NewFileSnapshotRecorder()

	dir := t.TempDir()
	f := filepath.Join(dir, "a.txt")
	if err := os.WriteFile(f, []byte("v0"), 0o644); err != nil {
		t.Fatal(err)
	}
	deps.snap.Record(f)
	deps.snap.Commit("", "add feature X")

	var out bytes.Buffer
	runRewind(&out, &deps, "/rewind")
	got := out.String()
	if !strings.Contains(got, "restore points") || !strings.Contains(got, "add feature X") {
		t.Errorf("listing missing expected content:\n%s", got)
	}
}

// /rewind N restores the file to its baseline and resets the conversation when
// the point's leaf is empty (it was the session's first turn).
func TestREPLRewindRestoresFiles(t *testing.T) {
	p := &replProvider{reply: "hi"}
	deps, _ := newTestDeps(t, p)
	deps.snap = agenttool.NewFileSnapshotRecorder()
	deps.agentCtx.Messages = agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser},
	}
	deps.persisted = 0

	dir := t.TempDir()
	f := filepath.Join(dir, "a.txt")
	if err := os.WriteFile(f, []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}
	deps.snap.Record(f) // baseline "original"
	if err := os.WriteFile(f, []byte("changed"), 0o644); err != nil {
		t.Fatal(err)
	}
	deps.snap.Commit("", "edit a.txt")

	var out bytes.Buffer
	runRewind(&out, &deps, "/rewind 1")

	if data, _ := os.ReadFile(f); string(data) != "original" {
		t.Errorf("file not restored: got %q, want original", string(data))
	}
	if len(deps.agentCtx.Messages) != 0 {
		t.Errorf("conversation not reset: %d messages remain", len(deps.agentCtx.Messages))
	}
	if len(deps.snap.Points()) != 0 {
		t.Errorf("journal not truncated after rewind")
	}
	if !strings.Contains(out.String(), "rewound to before point 1") {
		t.Errorf("missing confirmation:\n%s", out.String())
	}
}

// /rewind is unavailable when file tools are disabled (nil recorder).
func TestREPLRewindDisabled(t *testing.T) {
	p := &replProvider{reply: "hi"}
	deps, _ := newTestDeps(t, p)
	deps.snap = nil

	var out bytes.Buffer
	runRewind(&out, &deps, "/rewind")
	if !strings.Contains(out.String(), "unavailable") {
		t.Errorf("want unavailable message, got:\n%s", out.String())
	}
}

func TestRewindKeepsBranchOnSkippedFilesAndPersistsForcedRoot(t *testing.T) {
	deps, store := newTestDeps(t, &replProvider{})
	deps.snap = agenttool.NewFileSnapshotRecorder()
	deps.agentCtx.Messages = agentcore.MessageList{agentcore.UserMessage{RoleField: agentcore.RoleUser}}
	dir := t.TempDir()
	w := &agenttool.WriteTool{Root: dir, Snap: deps.snap}
	for _, name := range []string{"a", "b"} {
		res, err := w.Execute(t.Context(), "", []byte(`{"path":"`+name+`","content":"mine"}`), nil)
		if err != nil || res.IsError {
			t.Fatal(res, err)
		}
	}
	deps.snap.Commit("", "first")
	b := filepath.Join(dir, "b")
	if err := os.WriteFile(b, []byte("external"), 0600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	runRewind(&out, &deps, "/rewind 1")
	if deps.curLeaf == "" || len(deps.snap.Points()) != 1 || !strings.Contains(out.String(), "changed externally") || !strings.Contains(out.String(), "--force") {
		t.Fatal(out.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "a")); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	_, msgs, leaf, err := store.LoadActiveBranch(deps.header.ID, "")
	if err != nil || leaf != deps.curLeaf || len(msgs) != 1 {
		t.Fatal(leaf, err)
	}
	runRewind(&out, &deps, "/rewind 1 --force")
	_, msgs, leaf, err = store.LoadActiveBranch(deps.header.ID, "")
	if err != nil || leaf != "" || len(msgs) != 0 || len(deps.snap.Points()) != 0 {
		t.Fatal(leaf, err, out.String())
	}
	if got, err := os.ReadFile(b); err != nil || string(got) != "external" {
		t.Fatal(string(got), err)
	}
}
