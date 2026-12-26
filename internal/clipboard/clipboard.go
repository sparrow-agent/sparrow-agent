// Package clipboard writes text to the system clipboard by shelling out to the
// platform's clipboard utility (US-009, #125). It deliberately avoids any cgo or
// third-party dependency: it probes for the standard command-line tools
// (pbcopy on macOS, wl-copy / xclip / xsel on Linux) and pipes text to the first
// one that succeeds. When no utility is available it reports ErrUnavailable so the
// caller can degrade gracefully (e.g. print the text instead).
package clipboard

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

// ErrUnavailable is returned by Copy when no supported clipboard utility is
// found on the host, so the caller can fall back to printing the content.
var ErrUnavailable = errors.New("clipboard: no clipboard utility available")

// candidate is a clipboard-writing command: the executable plus the args that
// make it read the payload from stdin.
type candidate struct {
	name string
	args []string
}

// candidates returns the clipboard-write commands to try, in priority order,
// for the current OS. On macOS pbcopy is always present; on Linux the Wayland
// tool is preferred, then the two common X11 tools.
func candidates() []candidate {
	return candidatesForOS(runtime.GOOS)
}

func candidatesForOS(goos string) []candidate {
	switch goos {
	case "darwin":
		return []candidate{{name: "pbcopy"}}
	case "windows":
		psArgs := []string{"-NoProfile", "-Command", "[Console]::InputEncoding = [System.Text.Encoding]::UTF8; [Console]::In.ReadToEnd() | Set-Clipboard"}
		return []candidate{
			{name: "pwsh", args: psArgs},
			{name: "powershell", args: psArgs},
			{name: "clip"},
		}
	default: // linux and other unixes
		var tools []candidate
		if os.Getenv("WAYLAND_DISPLAY") != "" {
			tools = append(tools, candidate{name: "wl-copy"})
		}
		if os.Getenv("DISPLAY") != "" {
			tools = append(tools, candidate{name: "xclip", args: []string{"-selection", "clipboard"}}, candidate{name: "xsel", args: []string{"--clipboard", "--input"}})
		}
		return tools
	}
}

// Copy tries each available utility until one accepts the payload.
func Copy(text string) error { return copyWith(text, candidates(), 5*time.Second) }

func copyWith(text string, tools []candidate, timeout time.Duration) error {
	var failures []error
	for _, c := range tools {
		path, err := exec.LookPath(c.name)
		if err != nil {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		cmd := exec.CommandContext(ctx, path, c.args...)
		cmd.WaitDelay = 250 * time.Millisecond
		cmd.Stdin = strings.NewReader(text)
		err = cmd.Run()
		if err != nil && ctx.Err() != nil {
			err = ctx.Err()
		}
		cancel()
		if err == nil {
			return nil
		}
		failures = append(failures, err)
	}
	if len(failures) > 0 {
		return errors.Join(failures...)
	}
	return ErrUnavailable
}

// Available reports whether a clipboard utility is present, without writing
// anything. Useful for a caller that wants to phrase its output differently when
// it knows the copy will fail.
func Available() bool {
	for _, c := range candidates() {
		if _, err := exec.LookPath(c.name); err == nil {
			return true
		}
	}
	return false
}
