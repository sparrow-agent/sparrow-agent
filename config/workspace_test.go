package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestWorkspaceModeConfigDecodeAndValidate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("[workspace]\nmode = \"worktree\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := NewStore(path).Load()
	if err != nil || len(res.Diagnostics) != 0 {
		t.Fatalf("Load diagnostics=%+v err=%v", res.Diagnostics, err)
	}
	if res.Config.Workspace.Mode != "worktree" {
		t.Fatalf("workspace mode = %q", res.Config.Workspace.Mode)
	}
	res.Config.Workspace.Mode = "sandbox"
	if diags := Validate(res.Config); len(diags) == 0 || diags[0].Field != "workspace.mode" {
		t.Fatalf("expected workspace.mode error, got %+v", diags)
	}
}
