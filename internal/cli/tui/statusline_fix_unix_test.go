//go:build !windows

package tui

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestRunStatusLineCmdKillsProcessGroupOnTimeout(t *testing.T) {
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
