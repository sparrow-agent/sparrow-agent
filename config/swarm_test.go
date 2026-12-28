package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSwarmConfigTOMLDecodeAndClone(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	body := `
[swarm]
max_workers = 6
default_model = "fast"

[swarm.models]
fast = "deepseek/deepseek-chat @high"
`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := NewStore(path).Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Diagnostics) != 0 {
		t.Fatalf("unexpected diagnostics: %+v", res.Diagnostics)
	}
	if res.Config.Swarm.MaxWorkers != 6 || res.Config.Swarm.DefaultModel != "fast" || res.Config.Swarm.Models["fast"] != "deepseek/deepseek-chat @high" {
		t.Fatalf("swarm config decode = %+v", res.Config.Swarm)
	}
	cp := cloneConfig(res.Config)
	cp.Swarm.Models["fast"] = "changed"
	if res.Config.Swarm.Models["fast"] != "deepseek/deepseek-chat @high" {
		t.Fatal("cloneConfig aliased Swarm.Models map")
	}
	res.Config.Swarm.MaxWorkers = -1
	if diags := Validate(res.Config); len(diags) == 0 {
		t.Fatal("expected negative max_workers validation error")
	}
}
