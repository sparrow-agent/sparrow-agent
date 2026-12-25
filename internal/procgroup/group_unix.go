//go:build !windows

package procgroup

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"time"
)

// Configure puts cmd into its own process group so timeout or
// context cancellation kills the entire process tree rather than only the
// shell wrapper, and bounds pipe-close wait so orphaned descriptors cannot hang
// cmd.Run/cmd.Wait indefinitely.
func Configure(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if cmd.Cancel != nil {
		cmd.Cancel = func() error { return Kill(cmd) }
	}
	cmd.WaitDelay = 2 * time.Second
}

// Kill must be called before Wait can reap the group leader.
func Kill(cmd *exec.Cmd) error {
	err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	if errors.Is(err, syscall.ESRCH) {
		return os.ErrProcessDone
	}
	return err
}
