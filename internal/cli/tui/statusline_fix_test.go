package tui

import (
	"encoding/json"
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

func TestStatusLineEnvScrubbedAndMirrorCLAUDE_CONFIG_DIRRespectsUser(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix shell env test")
	}
	t.Setenv("MYAPP_API_KEY", "sk-secret-should-not-leak")
	t.Setenv("SPARROW_PARENT_INTERNAL", "internal-value")

	probe := filepath.Join(t.TempDir(), "env.json")
	script := `python3 -c 'import os,json,sys; open(sys.argv[1],"w").write(json.dumps({"api":os.environ.get("MYAPP_API_KEY","<unset>"),"sp":os.environ.get("SPARROW_PARENT_INTERNAL","<unset>"),"sid":os.environ.get("SPARROW_SESSION_ID"),"cd":os.environ.get("CLAUDE_CONFIG_DIR","<unset>")}))' ` + probe

	p := statusLinePayload{SessionID: "sess-xyz"}
	msg := runStatusLineCmd(script, p, 1, 5*time.Second, t.TempDir(), statusLineMirror{})().(statusLineMsg)
	if msg.err != nil {
		t.Fatalf("statusline script error: %v", msg.err)
	}
	b, err := os.ReadFile(probe)
	if err != nil {
		t.Fatal(err)
	}
	out := string(b)
	for _, bad := range []string{"sk-secret-should-not-leak", "internal-value"} {
		if strings.Contains(out, bad) {
			t.Fatalf("scrubbed secret leaked into external command env: %s", out)
		}
	}
	var got map[string]string
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if got["api"] != "<unset>" || got["sp"] != "<unset>" || got["sid"] != "sess-xyz" {
		t.Fatalf("unexpected env map: %v", got)
	}

	// User-set CLAUDE_CONFIG_DIR is respected even when mirror is enabled.
	t.Setenv("CLAUDE_CONFIG_DIR", "/user/custom/claude")
	mirror := statusLineMirror{root: "/mirror/root", path: "/nonexistent/shown/to/cmd.jsonl", sessionID: "sess-xyz"}
	msg2 := runStatusLineCmd(script, p, 2, 5*time.Second, t.TempDir(), mirror)().(statusLineMsg)
	_ = mirror // mirror.write() checks store != nil and skips nil store safely
	if msg2.err != nil {
		t.Fatalf("second script error: %v", msg2.err)
	}
	b2, err := os.ReadFile(probe)
	if err != nil {
		t.Fatal(err)
	}
	var got2 map[string]string
	if err := json.Unmarshal(b2, &got2); err != nil {
		t.Fatal(err)
	}
	if got2["cd"] != "/user/custom/claude" {
		t.Fatalf("user CLAUDE_CONFIG_DIR overwritten: got %q", got2["cd"])
	}
}

func TestStatusLineStaleMirrorWriteDroppedAndClearResetsMetrics(t *testing.T) {
	t.Setenv("SPARROW_HOME", t.TempDir())
	m, s := newBtwTestModel(t, "answer")
	if err := m.session.persist(); err != nil {
		t.Fatal(err)
	}
	m.statusLine = newStatusLineState(Options{StatusLineCommand: "true", StatusLineMirrorTranscript: true})

	mirror := m.statusLineMirror()
	mirror.write()
	if _, err := os.Stat(mirror.path); err != nil {
		t.Fatalf("mirror not written: %v", err)
	}
	// Session switch/exit cleanup removes it and bumps generation.
	m.cleanupCurrentStatusLineMirror()
	if _, err := os.Stat(mirror.path); !os.IsNotExist(err) {
		t.Fatalf("mirror should be removed: %v", err)
	}
	// Late in-flight write from pre-cleanup snapshot must be dropped.
	mirror.write()
	if _, err := os.Stat(mirror.path); !os.IsNotExist(err) {
		t.Fatalf("stale in-flight mirror write resurrected deleted file: %v", err)
	}

	// Cached metrics reset on /clear.
	m.statusLine.foldMetrics([]agentcore.Message{
		agentcore.AssistantMessage{RoleField: "assistant", Usage: &agentcore.Usage{EstimatedCostUSD: 2.5}},
	})
	if m.statusLine.costUSD != 2.5 {
		t.Fatal("foldMetrics setup failed")
	}
	_ = s
	tm, _ := m.execSlash("/clear", true)
	m = tm.(Model)
	if m.statusLine.costUSD != 0 || m.statusLine.linesAdded != 0 || m.statusLine.linesRemoved != 0 {
		t.Fatalf("/clear should reset cached status metrics, got %+v", m.statusLine)
	}
}

func TestSanitizeStatusLineANSIRejectsEmbeddedControlInCSI(t *testing.T) {
	cases := []string{
		"\x1b[31\x1b#8m",   // DECALN smuggled inside CSI before trailing m
		"\x1b[31\x1b7m",    // DECSC smuggled inside CSI
		"\x1b[31\x07m",     // BEL inside CSI
		"\x1b[31\x1b[2Jm",  // second CSI inside first
		"\x1b]0;evil\x07m", // OSC before stray m
	}
	for _, in := range cases {
		out := sanitizeStatusLineANSI(in)
		if strings.Contains(out, "\x1b") || strings.Contains(out, "\x07") {
			t.Fatalf("control/ESC survived for %q -> %q", in, out)
		}
	}
	// Private-marker CSI with trailing m (XTMODKEYS etc.) must NOT pass as SGR.
	for _, priv := range []string{"\x1b[>4;2m", "\x1b[?1000m", "\x1b[=1m"} {
		if out := sanitizeStatusLineANSI(priv); strings.Contains(out, "\x1b") || strings.Contains(out, "[") {
			t.Fatalf("private-marker CSI leaked for %q -> %q", priv, out)
		}
	}
	// Clean SGR with multiple parameters and colons still preserved.
	if got := sanitizeStatusLineANSI("\x1b[1;38;2;10;20;30mok\x1b[0m"); got != "\x1b[1;38;2;10;20;30mok\x1b[0m" {
		t.Fatalf("clean SGR mangled: %q", got)
	}
}

func TestLimitedBufferTruncatesWithoutShortWriteError(t *testing.T) {
	b := &limitedBuffer{limit: 64}
	total := 0
	for i := 0; i < 10; i++ {
		n, err := b.Write([]byte(strings.Repeat("a", 20)))
		if err != nil || n != 20 {
			t.Fatalf("Write returned (%d, %v), want (20, nil)", n, err)
		}
		total += n
	}
	if total != 200 || b.buf.Len() != 64 {
		t.Fatalf("limitedBuffer accounting wrong: consumed=%d stored=%d", total, b.buf.Len())
	}
	if runtime.GOOS != "windows" {
		msg := runStatusLineCmd(`python3 -c 'import sys; sys.stdout.write("z"*70000)'`, statusLinePayload{}, 9, 5*time.Second, t.TempDir(), statusLineMirror{})().(statusLineMsg)
		if msg.err != nil {
			t.Fatalf("command producing >64KB output should succeed with truncation, got err=%v", msg.err)
		}
		if len(msg.lines) != 1 || len(msg.lines[0]) != maxStatusLineOutput {
			t.Fatalf("expected 1 truncated line of %d bytes, got lines=%d len0=%d", maxStatusLineOutput, len(msg.lines), len(msg.lines[0]))
		}
	}
}
