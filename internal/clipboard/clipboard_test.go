package clipboard

// Tests for the clipboard helper (US-009, #125). Copy shells out to a platform
// utility, so we cannot assert the OS clipboard actually changed in a hermetic
// test. Instead we verify the graceful-degradation contract: with no utility on
// PATH, Copy returns ErrUnavailable (so the REPL can fall back to printing) and
// Available reports false. We control the environment by pointing PATH at an
// empty temp dir.

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"
)

// TestCopyUnavailableWhenNoUtility verifies Copy returns ErrUnavailable and
// Available returns false when PATH holds no clipboard utility. This is the
// contract the REPL relies on to degrade to printing.
func TestCopyUnavailableWhenNoUtility(t *testing.T) {
	// Point PATH at an empty dir so exec.LookPath finds no pbcopy/xclip/etc.
	empty := t.TempDir()
	t.Setenv("PATH", empty)

	if Available() {
		t.Error("Available() = true with empty PATH, want false")
	}
	err := Copy("hello")
	if !errors.Is(err, ErrUnavailable) {
		t.Errorf("Copy err = %v, want ErrUnavailable", err)
	}
}

// TestCopyUsesUtilityOnPath verifies Copy invokes a discovered utility and
// succeeds when the utility exits 0. We plant a fake executable named after the
// current platform's first candidate on PATH and confirm Copy returns nil.
func TestCopyUsesUtilityOnPath(t *testing.T) {
	t.Setenv("DISPLAY", ":0")
	cands := candidates()
	if len(cands) == 0 {
		t.Skip("no clipboard candidates for this platform")
	}
	dir := t.TempDir()
	name := cands[0].name
	if os.PathSeparator == '\\' {
		t.Skip("fake-executable planting not supported on Windows in this test")
	}
	// A trivial script that drains stdin and exits 0, using only shell builtins
	// (the test empties PATH, so external commands like `cat` are unavailable).
	script := "#!/bin/sh\nwhile read _; do :; done\nexit 0\n"
	path := dir + string(os.PathSeparator) + name
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake %s: %v", name, err)
	}
	t.Setenv("PATH", dir)

	if !Available() {
		t.Fatal("Available() = false after planting fake utility")
	}
	if err := Copy("payload"); err != nil {
		t.Errorf("Copy err = %v, want nil", err)
	}
}

func TestCandidatesForOS(t *testing.T) {
	darwin := candidatesForOS("darwin")
	if len(darwin) != 1 || darwin[0].name != "pbcopy" {
		t.Fatalf("darwin candidates = %+v, want [pbcopy]", darwin)
	}

	t.Setenv("WAYLAND_DISPLAY", "wayland-0")
	t.Setenv("DISPLAY", ":0")
	linux := candidatesForOS("linux")
	if len(linux) != 3 || linux[0].name != "wl-copy" || linux[1].name != "xclip" || linux[2].name != "xsel" {
		t.Fatalf("linux candidates = %+v, want [wl-copy, xclip, xsel]", linux)
	}

	win := candidatesForOS("windows")
	if len(win) != 3 || win[0].name != "pwsh" || win[1].name != "powershell" || win[2].name != "clip" {
		t.Fatalf("windows candidates = %+v, want [pwsh, powershell, clip]", win)
	}
	for i := 0; i < 2; i++ {
		joined := ""
		for _, a := range win[i].args {
			joined += a + " "
		}
		if len(win[i].args) == 0 || !containsAll(joined, "UTF8", "Set-Clipboard") {
			t.Errorf("windows candidate %q args = %v, want UTF8 Set-Clipboard command", win[i].name, win[i].args)
		}
	}
}

func containsAll(s string, subs ...string) bool {
	for _, sub := range subs {
		found := false
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func TestLinuxDisplaySelection(t *testing.T) {
	t.Setenv("WAYLAND_DISPLAY", "")
	t.Setenv("DISPLAY", ":0")
	if got := candidatesForOS("linux"); len(got) != 2 || got[0].name != "xclip" {
		t.Fatalf("X11 candidates: %v", got)
	}
	t.Setenv("DISPLAY", "")
	if len(candidatesForOS("linux")) != 0 {
		t.Fatal("offered display tools without a display")
	}
}

func TestCopyFallbackAndTimeout(t *testing.T) {
	if os.PathSeparator == '\\' {
		t.Skip("uses POSIX shell")
	}
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("DISPLAY", ":0")
	t.Setenv("WAYLAND_DISPLAY", "wayland-0")
	for name, script := range map[string]string{"wl-copy": "exit 1", "xclip": "read value; test \"$value\" = payload", "xsel": "exec /bin/sleep 10"} {
		if err := os.WriteFile(dir+"/"+name, []byte("#!/bin/sh\n"+script+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := copyWith("payload", candidatesForOS("linux")[:2], time.Second); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	err := copyWith("payload", []candidate{{name: "xsel"}}, 100*time.Millisecond)
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 2*time.Second {
		t.Fatalf("timeout: %v after %v", err, time.Since(start))
	}
}
