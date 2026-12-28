package subagentscmd

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sparrow-agent/sparrow-agent/internal/subagentstatus"
)

func seedTracker(t *testing.T, session, pane string) *subagentstatus.Tracker {
	t.Helper()
	path := filepath.Join(subagentstatus.Dir(), "pid-123-"+session+".json")
	tr := subagentstatus.NewWithOptions(subagentstatus.Options{
		Path: path, Session: session, Pane: pane, PID: os.Getpid(), Dir: "/tmp/work",
	})
	t.Cleanup(tr.Close)
	tr.Start("call-"+session, "task", "task "+session)
	tr.SetModel("call-"+session, "model-"+session)
	return tr
}

func TestRunJSONFiltersAndText(t *testing.T) {
	home := t.TempDir()
	t.Setenv("SPARROW_HOME", home)
	t.Setenv("SPARROW_PANE", "")
	t.Setenv("HYLA_PANE", "")

	seedTracker(t, "s-a", "pane-1")
	seedTracker(t, "s-b", "pane-2")

	var out, errOut bytes.Buffer
	code := Run([]string{"--json", "--session", "s-a"}, &out, &errOut)
	if code != 0 {
		t.Fatalf("Run code=%d stderr=%s", code, errOut.String())
	}
	var payload struct {
		Read      int64                     `json:"read"`
		Snapshots []subagentstatus.Snapshot `json:"snapshots"`
	}
	if err := json.Unmarshal(out.Bytes(), &payload); err != nil {
		t.Fatalf("json parse: %v\n%s", err, out.String())
	}
	if payload.Read == 0 || len(payload.Snapshots) != 1 || payload.Snapshots[0].Session != "s-a" {
		t.Fatalf("filtered JSON = %+v", payload)
	}
	subs := payload.Snapshots[0].Subagents
	if len(subs) != 1 || subs[0].Model != "model-s-a" {
		t.Fatalf("snapshot model field missing: %+v", subs)
	}

	out.Reset()
	if code := Run([]string{"--pane=pane-2"}, &out, &errOut); code != 0 {
		t.Fatalf("--pane= code=%d", code)
	}
	if got := out.String(); !strings.Contains(got, "pane pane-2") || strings.Contains(got, "session s-a") {
		t.Fatalf("pane text filter output:\n%s", got)
	}

	// SPARROW_PANE env applies only when no explicit filter and no --all.
	out.Reset()
	t.Setenv("SPARROW_PANE", "pane-1")
	Run([]string{"--json"}, &out, &errOut)
	json.Unmarshal(out.Bytes(), &payload)
	if len(payload.Snapshots) != 1 {
		t.Fatalf("default pane env filter failed: %d", len(payload.Snapshots))
	}
	out.Reset()
	Run([]string{"--json", "--all"}, &out, &errOut)
	json.Unmarshal(out.Bytes(), &payload)
	if len(payload.Snapshots) != 2 {
		t.Fatalf("--all should bypass default pane env filter, got %d", len(payload.Snapshots))
	}

	errOut.Reset()
	if code := Run([]string{"--unknown"}, &out, &errOut); code != 2 {
		t.Fatalf("unknown arg exit = %d, want 2", code)
	}
	if code := Run([]string{"--pane"}, &out, &errOut); code != 2 {
		t.Fatalf("missing --pane value exit = %d, want 2", code)
	}
}
