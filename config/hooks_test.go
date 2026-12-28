package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestConfigTOMLHooksDecodeAndClone(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	body := `
model = "test-model"

[hooks]
[[hooks.PreToolUse]]
matcher = "bash"
[[hooks.PreToolUse.hooks]]
type = "command"
command = "echo ok"
timeout = 7
[[hooks.PreToolUse.hooks]]
type = "prompt"
prompt = "decide"

[[hooks.Stop]]
[[hooks.Stop.hooks]]
type = "agent"
prompt = "inspect then decide"
`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := NewStore(path).Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(res.Diagnostics) != 0 {
		t.Fatalf("unexpected diagnostics (unknown keys?): %+v", res.Diagnostics)
	}
	pre := res.Config.Hooks["PreToolUse"]
	if len(pre) != 1 || pre[0].Matcher != "bash" || len(pre[0].Hooks) != 2 {
		t.Fatalf("PreToolUse decode = %+v", pre)
	}
	if pre[0].Hooks[0].Timeout == nil || *pre[0].Hooks[0].Timeout != 7 || pre[0].Hooks[1].Prompt != "decide" {
		t.Fatalf("hook fields decode = %+v", pre[0].Hooks)
	}

	cp := cloneConfig(res.Config)
	cp.Hooks["PreToolUse"][0].Hooks[0].Prompt = "changed"
	*cp.Hooks["PreToolUse"][0].Hooks[0].Timeout = 99
	if res.Config.Hooks["PreToolUse"][0].Hooks[0].Prompt == "changed" || *res.Config.Hooks["PreToolUse"][0].Hooks[0].Timeout != 7 {
		t.Fatal("cloneConfig aliased Hooks or Timeout pointer")
	}

	res.Config.Hooks["Stop"][0].Hooks[0].Prompt = ""
	if diags := Validate(res.Config); len(diags) == 0 || diags[0].Field != "hooks.Stop" {
		t.Fatalf("expected hooks.Stop validation error, got %+v", diags)
	}
}
