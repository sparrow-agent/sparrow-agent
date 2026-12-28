package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	pubconfig "github.com/sparrow-agent/sparrow-agent/config"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/config"
)

func TestWorkspaceFlagAndConfigPrecedence(t *testing.T) {
	opts1 := cliOptions{}
	applyFileConfig(&opts1, config.FileConfig{Workspace: pubconfig.WorkspaceConfig{Mode: "direct"}}, func(string) bool { return false })
	if opts1.workspace != "direct" {
		t.Fatalf("config should set workspace when flag unchanged, got %q", opts1.workspace)
	}
	// Fresh flag-bound value "worktree" with changed("workspace") == true.
	opts2 := cliOptions{workspace: "worktree"}
	applyFileConfig(&opts2, config.FileConfig{Workspace: pubconfig.WorkspaceConfig{Mode: "direct"}}, func(name string) bool { return name == "workspace" })
	if opts2.workspace != "worktree" {
		t.Fatalf("explicit CLI workspace flag must win, got %q", opts2.workspace)
	}

	home := t.TempDir()
	t.Setenv("SPARROW_HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg"))
	var out, errOut bytes.Buffer
	code := dispatch(context.Background(), cliOptions{workspace: "invalid-mode", prompt: "hi"}, &out, &errOut)
	if code != 2 || !strings.Contains(errOut.String(), "invalid --workspace") {
		t.Fatalf("dispatch invalid --workspace code=%d stderr=%q", code, errOut.String())
	}
}

func TestDoctorWorkspaceModeValidation(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(p, []byte("[workspace]\nmode = \"worktree\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if code := doctor(p, false, &out); code != 0 {
		t.Fatalf("doctor valid worktree returned %d: %s", code, out.String())
	}
	if err := os.WriteFile(p, []byte("[workspace]\nmode = \"bogus\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if code := doctor(p, false, &out); code == 0 {
		t.Fatalf("doctor invalid workspace.mode should report issue: %s", out.String())
	}
}
