package cli

import (
	"testing"

	"github.com/sparrow-agent/sparrow-agent/internal/session"
)

func TestSyncHeaderModel(t *testing.T) {
	h := session.SessionHeader{
		Model:      "claude-fable-5-2",
		ModelAlias: "anthropic",
		Provider:   "anthropic",
	}

	// Same model and provider keeps ModelAlias intact.
	SyncHeaderModel(&h, "claude-fable-5-2", "anthropic")
	if h.ModelAlias != "anthropic" {
		t.Fatalf("unchanged model should keep ModelAlias, got %q", h.ModelAlias)
	}

	// Changing model clears stale ModelAlias.
	SyncHeaderModel(&h, "gpt-5.4", "openai")
	if h.Model != "gpt-5.4" || h.Provider != "openai" || h.ModelAlias != "" {
		t.Fatalf("after model switch got (%q, %q, %q), want (gpt-5.4, openai, \"\")", h.Provider, h.Model, h.ModelAlias)
	}

	// Changing provider with same model also clears stale ModelAlias.
	h.ModelAlias = "custom-alias"
	SyncHeaderModel(&h, "gpt-5.4", "openrouter")
	if h.Provider != "openrouter" || h.ModelAlias != "" {
		t.Fatalf("after provider switch got (%q, %q, %q), want (openrouter, gpt-5.4, \"\")", h.Provider, h.Model, h.ModelAlias)
	}
}
