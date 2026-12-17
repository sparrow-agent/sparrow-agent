package agent

import (
	"testing"

	"github.com/sparrow-agent/sparrow-agent/internal/cli"
)

func TestSessionContextWindowOptions(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "test-key")
	t.Setenv("OPENROUTER_API_KEY", "test-key")
	t.Setenv("SPARROW_HOME", t.TempDir())

	// Preset model resolves its built-in context window (1M for gemini-4-neon).
	sessPreset, err := New(WithModel("gemini-4-neon"), WithoutTools())
	if err != nil {
		t.Fatalf("New(gemini-4-neon): %v", err)
	}
	defer sessPreset.Close()
	if sessPreset.runCfg.ContextWindow != 1_000_000 {
		t.Errorf("preset ContextWindow = %d, want 1000000", sessPreset.runCfg.ContextWindow)
	}

	// Unknown model falls back to cli.DefaultContextWindow.
	sessDefault, err := New(WithModel("openrouter/free"), WithoutTools())
	if err != nil {
		t.Fatalf("New(openrouter/free): %v", err)
	}
	defer sessDefault.Close()
	if sessDefault.runCfg.ContextWindow != cli.DefaultContextWindow {
		t.Errorf("fallback ContextWindow = %d, want %d", sessDefault.runCfg.ContextWindow, cli.DefaultContextWindow)
	}

	// Explicit WithContextWindow(500_000) overrides preset.
	sessOverride, err := New(WithModel("gemini-4-neon"), WithContextWindow(500_000), WithoutTools())
	if err != nil {
		t.Fatalf("New(WithContextWindow(500000)): %v", err)
	}
	defer sessOverride.Close()
	if sessOverride.runCfg.ContextWindow != 500_000 {
		t.Errorf("override ContextWindow = %d, want 500000", sessOverride.runCfg.ContextWindow)
	}

	// Explicit WithContextWindow(0) disables auto-compaction.
	sessZero, err := New(WithModel("gemini-4-neon"), WithContextWindow(0), WithoutTools())
	if err != nil {
		t.Fatalf("New(WithContextWindow(0)): %v", err)
	}
	defer sessZero.Close()
	if sessZero.runCfg.ContextWindow != 0 {
		t.Errorf("zero ContextWindow = %d, want 0", sessZero.runCfg.ContextWindow)
	}

	// Negative WithContextWindow returns an error.
	if _, err := New(WithModel("openrouter/free"), WithContextWindow(-1), WithoutTools()); err == nil {
		t.Fatal("New(WithContextWindow(-1)) = nil error, want validation error")
	}
}
