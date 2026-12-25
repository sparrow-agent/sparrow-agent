//go:build windows

package procgroup

import (
	"os/exec"
	"time"
)

func Configure(cmd *exec.Cmd) {
	cmd.WaitDelay = 2 * time.Second
}

func Kill(cmd *exec.Cmd) error { return cmd.Process.Kill() }
