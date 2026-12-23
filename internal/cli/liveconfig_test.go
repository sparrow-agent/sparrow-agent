package cli

import (
	"testing"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/config"
	"github.com/sparrow-agent/sparrow-agent/internal/compaction"
)

func TestResolveContextWindowPrecedence(t *testing.T) {
	// 1. CLI override beats everything (including [[models]] and preset).
	if got := ResolveContextWindow(500_000, 300_000, "google", "gemini-4-neon", 256_000); got != 500_000 {
		t.Errorf("CLI override = %d, want 500000", got)
	}
	// 2. [[models]].context_window beats built-in preset and top-level default.
	if got := ResolveContextWindow(0, 300_000, "google", "gemini-4-neon", 256_000); got != 300_000 {
		t.Errorf("entry window = %d, want 300000", got)
	}
	// 3. Built-in preset beats top-level config default (prevents 1M custom top-level
	// from overriding a 128K built-in model like deepseek-flash).
	if got := ResolveContextWindow(0, 0, "deepseek", "deepseek-flash", 1_000_000); got != 128_000 {
		t.Errorf("preset vs top-level = %d, want 128000", got)
	}
	if got := ResolveContextWindow(0, 0, "kimi-coding", "k3.1-pro", 1_000_000); got != 256_000 {
		t.Errorf("kimi preset = %d, want 256000", got)
	}
	// 4. Unknown/custom model uses top-level config default when set.
	if got := ResolveContextWindow(0, 0, "openai", "custom-unknown-model", 1_000_000); got != 1_000_000 {
		t.Errorf("top-level fallback = %d, want 1000000", got)
	}
	// 5. Fallback to DefaultContextWindow (128000).
	if got := ResolveContextWindow(0, 0, "openai", "custom-unknown-model", 0); got != DefaultContextWindow {
		t.Errorf("default fallback = %d, want %d", got, DefaultContextWindow)
	}
}

func TestEffectiveCompactionSettingsAndLiveConfig(t *testing.T) {
	// Unset max_context keeps MaxContext = 0.
	s0 := EffectiveCompactionSettings(200_000, config.MaxContext{})
	if s0 != compaction.DefaultCompactionSettings {
		t.Errorf("unset MaxContext = %+v, want DefaultCompactionSettings", s0)
	}

	// Percentage resolves against current window.
	mcPct, err := config.ParseMaxContext("50%")
	if err != nil {
		t.Fatal(err)
	}
	live := &LiveConfig{ContextWindow: 1_000_000, MaxContext: mcPct}
	if s := live.CompactionSettings(); s.MaxContext != 500_000 {
		t.Errorf("50%% of 1M = %d, want 500000", s.MaxContext)
	}
	// Changing ContextWindow dynamically updates resolved MaxContext.
	live.ContextWindow = 200_000
	if s := live.CompactionSettings(); s.MaxContext != 100_000 {
		t.Errorf("50%% of 200K = %d, want 100000", s.MaxContext)
	}

	// Absolute cap resolves verbatim (consumer/EffectiveThreshold clamps to window-reserve).
	mcAbs, err := config.ParseMaxContext("300K")
	if err != nil {
		t.Fatal(err)
	}
	if s := EffectiveCompactionSettings(200_000, mcAbs); s.MaxContext != 300_000 {
		t.Errorf("300K MaxContext = %d, want 300000", s.MaxContext)
	}

	// Nil receiver is safe.
	var nilLive *LiveConfig
	if s := nilLive.CompactionSettings(); s != compaction.DefaultCompactionSettings {
		t.Errorf("nil LiveConfig.CompactionSettings = %+v", s)
	}
}

func TestFormatTokenCount(t *testing.T) {
	cases := []struct {
		in   int
		want string
	}{
		{0, "0"},
		{1_000_000, "1M"},
		{1_500_000, "1.5M"},
		{256_000, "256K"},
		{200_000, "200K"},
		{128_000, "128K"},
		{12345, "12345"},
	}
	for _, tc := range cases {
		if got := FormatTokenCount(tc.in); got != tc.want {
			t.Errorf("FormatTokenCount(%d) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestResolveModelThinkingLevelPrecedence(t *testing.T) {
	if got := ResolveModelThinkingLevel(agentcore.ThinkingXHigh, agentcore.ThinkingHigh, agentcore.ThinkingLow); got != agentcore.ThinkingXHigh {
		t.Errorf("CLI override = %q, want xhigh", got)
	}
	if got := ResolveModelThinkingLevel("", agentcore.ThinkingHigh, agentcore.ThinkingLow); got != agentcore.ThinkingHigh {
		t.Errorf("entry override = %q, want high", got)
	}
	if got := ResolveModelThinkingLevel("", "", agentcore.ThinkingLow); got != agentcore.ThinkingLow {
		t.Errorf("default fallback = %q, want low", got)
	}
	if got := ResolveModelThinkingLevel("", "", ""); got != "" {
		t.Errorf("all empty = %q, want empty", got)
	}
}

func TestNewLiveConfigResolvesThinkingLevel(t *testing.T) {
	models := []config.ModelConfig{
		{ID: "high-entry", ThinkingLevel: "high"},
		{ID: "bad-entry", ThinkingLevel: "ultra"},
	}

	// Explicit ThinkingLevel is preserved verbatim.
	explicit := NewLiveConfig(LiveConfigParams{
		Model:                 "high-entry",
		Models:                models,
		ThinkingLevel:         agentcore.ThinkingMinimal,
		ThinkingLevelOverride: agentcore.ThinkingXHigh,
		DefaultThinkingLevel:  agentcore.ThinkingLow,
	})
	if explicit.ThinkingLevel != agentcore.ThinkingMinimal {
		t.Errorf("explicit ThinkingLevel = %q, want minimal", explicit.ThinkingLevel)
	}

	// Empty ThinkingLevel resolves CLI override > entry > default.
	fromCLI := NewLiveConfig(LiveConfigParams{
		Model:                 "high-entry",
		Models:                models,
		ThinkingLevelOverride: agentcore.ThinkingXHigh,
		DefaultThinkingLevel:  agentcore.ThinkingLow,
	})
	if fromCLI.ThinkingLevel != agentcore.ThinkingXHigh {
		t.Errorf("CLI override ThinkingLevel = %q, want xhigh", fromCLI.ThinkingLevel)
	}

	fromEntry := NewLiveConfig(LiveConfigParams{
		Model:                "high-entry",
		Models:               models,
		DefaultThinkingLevel: agentcore.ThinkingLow,
	})
	if fromEntry.ThinkingLevel != agentcore.ThinkingHigh {
		t.Errorf("entry ThinkingLevel = %q, want high", fromEntry.ThinkingLevel)
	}

	// Invalid entry thinking_level falls back to DefaultThinkingLevel.
	fromBadEntry := NewLiveConfig(LiveConfigParams{
		Model:                "bad-entry",
		Models:               models,
		DefaultThinkingLevel: agentcore.ThinkingLow,
	})
	if fromBadEntry.ThinkingLevel != agentcore.ThinkingLow {
		t.Errorf("bad entry ThinkingLevel = %q, want low", fromBadEntry.ThinkingLevel)
	}
}
