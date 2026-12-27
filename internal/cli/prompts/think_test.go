package prompts

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	pubconfig "github.com/sparrow-agent/sparrow-agent/config"
	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/cli"
	internalconfig "github.com/sparrow-agent/sparrow-agent/internal/cli/config"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
	"github.com/sparrow-agent/sparrow-agent/internal/runtime"
)

// TestThinkCommandSwitchesLevel verifies /think mutates the live thinking level
// so the next turn picks it up, and that a bare /think reports the current level.
func TestThinkCommandSwitchesLevel(t *testing.T) {
	live := &cli.LiveConfig{Model: "test", ProviderName: "test", ThinkingLevel: agentcore.ThinkingMedium}
	reg := runtime.NewSlashRegistry()
	RegisterLiveCommands(reg, live, nil)

	out, err := reg.ResolveOutcome("/think high")
	if err != nil {
		t.Fatalf("ResolveOutcome /think high: %v", err)
	}
	if live.ThinkingLevel != agentcore.ThinkingHigh {
		t.Errorf("ThinkingLevel = %q, want high", live.ThinkingLevel)
	}
	if !strings.Contains(out.Message, "high") {
		t.Errorf("message = %q, want it to mention high", out.Message)
	}

	// Bare /think reports the current level without changing it.
	out, err = reg.ResolveOutcome("/think")
	if err != nil {
		t.Fatalf("ResolveOutcome /think: %v", err)
	}
	if live.ThinkingLevel != agentcore.ThinkingHigh {
		t.Errorf("bare /think mutated level to %q", live.ThinkingLevel)
	}
	if !strings.Contains(out.Message, "high") {
		t.Errorf("bare /think message = %q, want current level high", out.Message)
	}
}

func TestThinkPersistsConfiguredLevel(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("model = \"test\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	live := &cli.LiveConfig{Model: "test", ProviderName: "test", ConfigPath: path}
	reg := runtime.NewSlashRegistry()
	RegisterLiveCommands(reg, live, nil)

	out, err := reg.ResolveOutcome("/think high")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.Message, "saved to") {
		t.Fatalf("missing persistence confirmation: %q", out.Message)
	}
	cfg, err := internalconfig.LoadFileConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ThinkingLevel != "high" || cfg.Model != "test" {
		t.Fatalf("persisted config = %+v", cfg)
	}
}

// TestThinkCommandRejectsInvalid verifies an unknown level is rejected and the
// live level is left unchanged.
func TestThinkCommandRejectsInvalid(t *testing.T) {
	live := &cli.LiveConfig{Model: "test", ProviderName: "test", ThinkingLevel: agentcore.ThinkingLow}
	reg := runtime.NewSlashRegistry()
	RegisterLiveCommands(reg, live, nil)

	out, err := reg.ResolveOutcome("/think bogus")
	if err != nil {
		t.Fatalf("ResolveOutcome /think bogus: %v", err)
	}
	if live.ThinkingLevel != agentcore.ThinkingLow {
		t.Errorf("invalid level changed ThinkingLevel to %q", live.ThinkingLevel)
	}
	if !strings.Contains(out.Message, "invalid") {
		t.Errorf("message = %q, want an invalid-level notice", out.Message)
	}
}

// TestEffortAliasesThink verifies /effort behaves identically to /think: it
// switches the live thinking level and a bare /effort reports the current level.
func TestEffortAliasesThink(t *testing.T) {
	live := &cli.LiveConfig{Model: "test", ProviderName: "test", ThinkingLevel: agentcore.ThinkingMedium}
	reg := runtime.NewSlashRegistry()
	RegisterLiveCommands(reg, live, nil)

	out, err := reg.ResolveOutcome("/effort high")
	if err != nil {
		t.Fatalf("ResolveOutcome /effort high: %v", err)
	}
	if live.ThinkingLevel != agentcore.ThinkingHigh {
		t.Errorf("ThinkingLevel = %q, want high", live.ThinkingLevel)
	}
	if !strings.Contains(out.Message, "high") {
		t.Errorf("message = %q, want it to mention high", out.Message)
	}

	out, err = reg.ResolveOutcome("/effort")
	if err != nil {
		t.Fatalf("ResolveOutcome /effort: %v", err)
	}
	if !strings.Contains(out.Message, "high") {
		t.Errorf("bare /effort message = %q, want current level high", out.Message)
	}
}

// TestThinkAndEffortInvokeOnModelSwitchOnlyOnChange verifies /think and /effort
// notify OnModelSwitch with the updated level on valid changes, and do not fire
// for bare queries or invalid levels.
func TestThinkAndEffortInvokeOnModelSwitchOnlyOnChange(t *testing.T) {
	var seen []agentcore.ThinkingLevel
	live := &cli.LiveConfig{
		Model:         "test",
		ProviderName:  "test",
		ThinkingLevel: agentcore.ThinkingMedium,
		OnModelSwitch: func(l *cli.LiveConfig, _ *provider.CredentialStore) {
			seen = append(seen, l.ThinkingLevel)
		},
	}
	reg := runtime.NewSlashRegistry()
	RegisterLiveCommands(reg, live, nil)

	for _, cmd := range []string{"/think", "/think bogus", "/effort", "/effort invalid"} {
		if _, err := reg.ResolveOutcome(cmd); err != nil {
			t.Fatalf("ResolveOutcome %q: %v", cmd, err)
		}
	}
	if len(seen) != 0 {
		t.Fatalf("OnModelSwitch fired on no-op/invalid commands: %v", seen)
	}

	if _, err := reg.ResolveOutcome("/think low"); err != nil {
		t.Fatalf("ResolveOutcome /think low: %v", err)
	}
	if _, err := reg.ResolveOutcome("/effort xhigh"); err != nil {
		t.Fatalf("ResolveOutcome /effort xhigh: %v", err)
	}
	if len(seen) != 2 || seen[0] != agentcore.ThinkingLow || seen[1] != agentcore.ThinkingXHigh {
		t.Fatalf("OnModelSwitch levels = %v, want [low xhigh]", seen)
	}
}

func TestThinkUpdatesSamplingParamsAndNotifiesCallback(t *testing.T) {
	f64 := func(v float64) *float64 { return &v }
	var observedTemp *float64
	live := &cli.LiveConfig{
		Model:         "gw-m",
		ProviderName:  "openai",
		ThinkingLevel: agentcore.ThinkingOff,
		ActiveModelEntry: &pubconfig.ModelEntry{
			ID: "gw-m",
			SamplingParamsByThinkingLevel: map[string]pubconfig.SamplingParams{
				"off":    {Temperature: f64(0.2)},
				"medium": {Temperature: f64(0.5)},
			},
		},
		OnModelSwitch: func(l *cli.LiveConfig, _ *provider.CredentialStore) {
			observedTemp, _ = l.SamplingParams()
		},
	}
	reg := runtime.NewSlashRegistry()
	RegisterLiveCommands(reg, live, nil)

	if _, err := reg.ResolveOutcome("/think medium"); err != nil {
		t.Fatalf("ResolveOutcome /think medium: %v", err)
	}
	if observedTemp == nil || *observedTemp != 0.5 {
		t.Fatalf("OnModelSwitch observed temp = %v, want 0.5", observedTemp)
	}
}
