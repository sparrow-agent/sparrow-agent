// Tests for background bash execution: launching a detached job, draining its
// output incrementally via bash_output, and terminating a long-running job with
// kill_bash. These exercise the shared BashJobStore wiring end to end.
package agenttool

import (
	"context"
	"encoding/json"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
)

func runBGTool(t *testing.T, tool agentcore.AgentTool, args map[string]any) (agentcore.AgentToolResult, error) {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("marshal args: %v", err)
	}
	return tool.Execute(context.Background(), "call-1", raw, nil)
}

// A background command returns immediately with a bash_id, then bash_output
// drains its output and reports it exited.
func TestBashBackgroundRunAndOutput(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("bash not available on windows")
	}
	jobs := NewBashJobStore()
	bash := &BashTool{Jobs: jobs}
	out := &BashOutputTool{Jobs: jobs}

	res, gerr := runBGTool(t, bash, map[string]any{"command": "echo bg-hello", "run_in_background": true})
	if gerr != nil {
		t.Fatalf("unexpected error: %v", gerr)
	}
	details, ok := res.Details.(map[string]any)
	if !ok || details["background"] != true {
		t.Fatalf("expected background details, got %+v", res.Details)
	}
	id, _ := details["bash_id"].(string)
	if id == "" {
		t.Fatalf("no bash_id returned")
	}

	// Poll bash_output until the job exits and produced its line.
	var text string
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		r, err := runBGTool(t, out, map[string]any{"bash_id": id})
		if err != nil {
			t.Fatalf("bash_output: %v", err)
		}
		text += resultText(r)
		d, _ := r.Details.(map[string]any)
		if d["status"] == string(BashExited) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !strings.Contains(text, "bg-hello") {
		t.Errorf("output = %q, want to contain bg-hello", text)
	}
	if !strings.Contains(text, "exited") {
		t.Errorf("status never reported exited: %q", text)
	}
}

// kill_bash terminates a long-running background job and it stops running.
func TestBashBackgroundKill(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("bash not available on windows")
	}
	jobs := NewBashJobStore()
	bash := &BashTool{Jobs: jobs}
	kill := &BashKillTool{Jobs: jobs}
	out := &BashOutputTool{Jobs: jobs}

	res, gerr := runBGTool(t, bash, map[string]any{"command": "sleep 30", "run_in_background": true})
	if gerr != nil {
		t.Fatalf("unexpected error: %v", gerr)
	}
	id := res.Details.(map[string]any)["bash_id"].(string)

	kr, err := runBGTool(t, kill, map[string]any{"bash_id": id})
	if err != nil {
		t.Fatalf("kill_bash: %v", err)
	}
	if killed, _ := kr.Details.(map[string]any)["killed"].(bool); !killed {
		t.Errorf("expected killed=true, got %+v", kr.Details)
	}

	r, _ := runBGTool(t, out, map[string]any{"bash_id": id})
	if r.Details.(map[string]any)["status"] == string(BashExited) {
		return
	}
	t.Errorf("job still running after kill")
}

// bash_output and kill_bash report a clear error for an unknown id.
func TestBashControlUnknownID(t *testing.T) {
	jobs := NewBashJobStore()
	out := &BashOutputTool{Jobs: jobs}
	kill := &BashKillTool{Jobs: jobs}

	r, _ := runBGTool(t, out, map[string]any{"bash_id": "bash_99"})
	if !strings.Contains(resultText(r), "no background command") {
		t.Errorf("bash_output on unknown id should error, got %q", resultText(r))
	}
	r, _ = runBGTool(t, kill, map[string]any{"bash_id": "bash_99"})
	if !strings.Contains(resultText(r), "no background command") {
		t.Errorf("kill_bash on unknown id should error, got %q", resultText(r))
	}
}

// run_in_background without a store wired reports it is unavailable.
func TestBashBackgroundNoStore(t *testing.T) {
	bash := &BashTool{}
	r, err := runBGTool(t, bash, map[string]any{"command": "echo x", "run_in_background": true})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(resultText(r), "not available") {
		t.Errorf("expected unavailable message when no store is wired, got %q", resultText(r))
	}
}

func TestBashBackgroundKillAllConcurrentStartNoRace(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("bash not available on windows")
	}
	for iter := 0; iter < 10; iter++ {
		jobs := NewBashJobStore()
		bash := &BashTool{Jobs: jobs}
		var wg sync.WaitGroup
		for g := 0; g < 4; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, _ = runBGTool(t, bash, map[string]any{"command": "sleep 15", "run_in_background": true, "timeout_ms": 15000})
			}()
		}
		jobs.KillAll()
		wg.Wait()

		r, err := runBGTool(t, bash, map[string]any{"command": "sleep 15", "run_in_background": true})
		if err != nil {
			t.Fatalf("post-KillAll Execute error: %v", err)
		}
		if !strings.Contains(resultText(r), "closed") {
			t.Fatalf("post-KillAll result = %q, want closed error", resultText(r))
		}
		for _, j := range jobs.List() {
			status, _, _ := j.snapshot()
			if status != BashExited {
				t.Fatalf("job %s still %s after KillAll", j.ID, status)
			}
		}
	}
}

func TestBashBackgroundDisabledSchemaAndExecute(t *testing.T) {
	hasBGProp := func(t *testing.T, tool *BashTool) bool {
		t.Helper()
		var schema struct {
			Properties map[string]any `json:"properties"`
		}
		if err := json.Unmarshal(tool.Schema(), &schema); err != nil {
			t.Fatalf("unmarshal schema: %v", err)
		}
		_, ok := schema.Properties["run_in_background"]
		return ok
	}

	assertHidden := func(t *testing.T, name string, tool *BashTool) {
		t.Helper()
		desc := tool.Description()
		for _, tok := range []string{"run_in_background", "bash_output", "kill_bash"} {
			if strings.Contains(desc, tok) {
				t.Errorf("%s Description() unexpectedly mentions %q: %q", name, tok, desc)
			}
		}
		if hasBGProp(t, tool) {
			t.Errorf("%s Schema() unexpectedly exposes run_in_background", name)
		}
	}

	assertHidden(t, "nil Jobs", &BashTool{})

	jobs := NewBashJobStore()
	defer jobs.KillAll()
	disabled := &BashTool{Jobs: jobs, DisableBackground: true}
	assertHidden(t, "DisableBackground", disabled)

	res, err := runBGTool(t, disabled, map[string]any{"command": "echo x", "run_in_background": true})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	got := resultText(res)
	if !strings.Contains(got, "not available") || !strings.Contains(got, "bash_output") || !strings.Contains(got, "kill_bash") {
		t.Fatalf("unexpected disabled background message: %q", got)
	}
	if len(jobs.List()) != 0 {
		t.Fatalf("expected no background jobs started, got %d", len(jobs.List()))
	}

	if runtime.GOOS != "windows" {
		syncRes, syncErr := runBGTool(t, disabled, map[string]any{"command": "echo sync-ok"})
		if syncErr != nil || !strings.Contains(resultText(syncRes), "sync-ok") {
			t.Fatalf("sync command failed: res=%q err=%v", resultText(syncRes), syncErr)
		}
	}

	enabled := &BashTool{Jobs: jobs}
	if !strings.Contains(enabled.Description(), "run_in_background") || !hasBGProp(t, enabled) {
		t.Fatalf("enabled BashTool must advertise run_in_background: %q", enabled.Description())
	}
}
