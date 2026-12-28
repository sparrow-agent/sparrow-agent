package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSemanticConfigDecodeAndClone(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(p, []byte("[semantic]\nenabled = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := NewStore(p).Load()
	if err != nil || len(res.Diagnostics) != 0 {
		t.Fatalf("Load diags=%+v err=%v", res.Diagnostics, err)
	}
	if !res.Config.Semantic.IsEnabled() {
		t.Fatal("expected semantic enabled")
	}
	cp := cloneConfig(res.Config)
	*cp.Semantic.Enabled = false
	if !res.Config.Semantic.IsEnabled() {
		t.Fatal("cloneConfig aliased Semantic.Enabled pointer")
	}
}
