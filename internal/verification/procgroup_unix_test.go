//go:build !windows

package verification

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestGoTestVerifierTimeoutKillsProcessGroup(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	dir := writeTempGoMod(t, map[string]string{
		"a_test.go": `package tmp
import (
	"os"
	"os/exec"
	"strconv"
	"testing"
	"time"
)
func TestSpawnSleeper(t *testing.T) {
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil { t.Fatal(err) }
	_ = os.WriteFile(os.Getenv("SPARROW_TEST_PID_FILE"), []byte(strconv.Itoa(cmd.Process.Pid)), 0o644)
	time.Sleep(30 * time.Second)
}
`,
	})
	started := time.Now()
	tctx, tcancel := context.WithTimeout(context.Background(), 2500*time.Millisecond)
	defer tcancel()
	evs, err := (GoTestVerifier{}).Run(tctx, VerifyRequest{
		WorkingDir: dir,
		Env:        []string{"SPARROW_TEST_PID_FILE=" + pidFile},
		Criterion:  Criterion{ID: "hang", Verifier: "go_test"},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if time.Since(started) > 12*time.Second {
		t.Fatalf("timeout took too long; process group may have leaked: %v", time.Since(started))
	}
	if evs[0].Status != StatusCancelled {
		t.Fatalf("expected StatusCancelled on timeout, got %v (%s)", evs[0].Status, evs[0].Summary)
	}
	raw, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("test did not write child pid before timeout: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatalf("bad pid %q: %v", raw, err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if syscall.Kill(pid, 0) != nil {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("spawned child pid %d still running after process-group kill", pid)
}
