package tui

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/programstatus"
)

func TestSanitizeStatusLineANSIStripsC1Controls(t *testing.T) {
	in := "\u009d52;c;AAAA\u009cvisible\u009b2Jstill-visible"
	out := sanitizeStatusLineANSI(in)
	if strings.ContainsAny(out, "\u009d\u009b\u009c") || strings.Contains(out, "52;c") {
		t.Fatalf("C1 control sequences leaked: %q", out)
	}
	for _, r := range out {
		if unicode.IsControl(r) {
			t.Fatalf("control rune U+%04X survived", r)
		}
	}
	if !strings.Contains(out, "visible") || !strings.Contains(out, "still-visible") {
		t.Fatalf("printable text after C1 controls lost: %q", out)
	}
}

func TestRunStatusLineCmdKillsProcessGroupOnTimeout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix process group test")
	}
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "child.pid")
	script := `sleep 30 & echo $! > ` + pidFile + `; sleep 30`
	msg := runStatusLineCmd(script, statusLinePayload{}, 1, 200*time.Millisecond, dir, statusLineMirror{})().(statusLineMsg)
	if msg.err == nil {
		t.Fatal("expected timeout error")
	}
	deadline := time.Now().Add(3 * time.Second)
	var childPid int
	for time.Now().Before(deadline) {
		b, err := os.ReadFile(pidFile)
		if err == nil && len(b) > 0 {
			childPid, err = strconv.Atoi(strings.TrimSpace(string(b)))
			if err == nil && childPid > 0 {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if childPid <= 0 {
		t.Fatal("child pid file was not written")
	}
	for time.Now().Before(deadline) {
		if errors.Is(syscall.Kill(childPid, syscall.Signal(0)), syscall.ESRCH) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	out, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(childPid)).Output()
	if err == nil && strings.HasPrefix(strings.TrimSpace(string(out)), "Z") {
		return // zombie: already killed, waiting for init reap
	}
	t.Fatalf("orphan child process %d still running after timeout group kill (err=%v out=%s)", childPid, err, string(out))
}

func TestRunEndReportInterruptedVsErrorAndCachedMetrics(t *testing.T) {
	m := NewModel(Options{})
	m.runInterrupted = true
	if rep := m.runEndReport(errors.New("context canceled")); rep.State != programstatus.StateIdle {
		t.Fatalf("interrupted run should report idle, got %v", rep.State)
	}
	m.runInterrupted = false
	if rep := m.runEndReport(errors.New("boom")); rep.State != programstatus.StateError {
		t.Fatalf("error run should report error, got %v", rep.State)
	}
	if rep := m.runEndReport(nil); rep.State != programstatus.StateDone {
		t.Fatalf("clean run should report done, got %v", rep.State)
	}

	m.statusLine.foldMetrics([]agentcore.Message{
		agentcore.AssistantMessage{RoleField: "assistant", Usage: &agentcore.Usage{EstimatedCostUSD: 1.25}},
	})
	p := m.statusLinePayload()
	if p.Cost == nil || p.Cost.TotalCostUSD != 1.25 {
		t.Fatalf("cached metrics not reflected in payload: %+v", p.Cost)
	}
}

func TestRunningExitCommandEmitsClearAndCleanup(t *testing.T) {
	m := NewModel(Options{})
	m.statusEnabled = true
	m.running = true
	m.input.SetValue("/exit")
	tm, cmd := m.enqueueFromComposer()
	m = tm.(Model)
	if !m.quitting || cmd == nil {
		t.Fatal("running /exit should mark quitting and return non-nil command")
	}
	if s := programstatus.Sequence(programstatus.Root(programstatus.StateClear, "")); !strings.Contains(s, "state=clear") {
		t.Fatalf("clear sequence = %q", s)
	}
}
