package config

import (
	"sync"
	"testing"
)

func TestCatalog_LabelCompatMergeAndRank(t *testing.T) {
	userModels := []ModelEntry{
		// User model overriding a preset with Label (display name) preserved and
		// ContextWindow inherited from preset.
		{
			ID:       "claude-sonnet-5-5",
			Provider: "anthropic",
			Label:    "My Sonnet 5.5",
			Tags:     []string{"coding", "fast"},
			Rank:     50,
		},
		// Custom model declared first among Rank=100 entries.
		{
			ID:       "my-custom-top",
			Provider: "my-gw",
			Label:    "Top Custom",
			Badge:    "draft",
			Rank:     100,
		},
		// Bare ID matching a built-in preset inherits provider + context_window.
		{
			ID:    "deepseek-flash",
			Label: "DS Flash",
		},
	}

	cat := NewCatalog(userModels)
	// Discovered entry should fill ContextWindow only if user didn't set it,
	// and must not override user Label.
	cat.MergeDiscovered("anthropic", []ModelEntry{
		{ID: "claude-sonnet-5-5", Label: "Discovered Sonnet", Badge: "remote", ContextWindow: IntVal(999999)},
	})
	cat.MergeDiscovered("ollama", []ModelEntry{
		{ID: "qwen3:8b"},
	})

	// Default() is highest Rank entry.
	def, ok := cat.Default()
	if !ok || def.ID != "my-custom-top" || def.Badge != "draft" {
		t.Fatalf("Default() = (%+v, %v), want my-custom-top with badge draft", def, ok)
	}

	// User overrides discovered and preset; unset fields fall back.
	sonnet, ok := cat.Lookup("anthropic", "claude-sonnet-5-5")
	if !ok {
		t.Fatal("Lookup(anthropic, claude-sonnet-5-5) not found")
	}
	if sonnet.Label != "My Sonnet 5.5" {
		t.Errorf("Label = %q, want My Sonnet 5.5", sonnet.Label)
	}
	if sonnet.Badge != "custom" {
		t.Errorf("Badge = %q, want default custom for user entry", sonnet.Badge)
	}
	// ContextWindow inherited from discovered (layer 1 beats preset layer 0).
	if sonnet.ContextWindow.Int != 999999 {
		t.Errorf("ContextWindow = %+v, want 999999 from discovered layer", sonnet.ContextWindow)
	}

	// Bare user ID inherits preset provider & context window.
	ds, ok := cat.Lookup("deepseek", "deepseek-flash")
	if !ok || ds.Label != "DS Flash" || ds.ContextWindow.Int != 128_000 {
		t.Errorf("deepseek-flash = (%+v, %v), want label DS Flash & 128000 window", ds, ok)
	}

	// Local discovered entry gets badge "local".
	qwen, ok := cat.Lookup("ollama", "qwen3:8b")
	if !ok || qwen.Badge != "local" {
		t.Errorf("ollama qwen3:8b = (%+v, %v), want badge local", qwen, ok)
	}
}

func TestCatalog_FirstUserModelIsDefaultWhenRanksEqual(t *testing.T) {
	cat := NewCatalog([]ModelEntry{
		{ID: "z-first", Provider: "custom-a"},
		{ID: "a-second", Provider: "custom-b"},
	})
	def, ok := cat.Default()
	if !ok || def.ID != "z-first" {
		t.Fatalf("Default() = (%+v, %v), want z-first (declaration order)", def, ok)
	}
}

func TestCatalog_GradedFuzzySearchAndFilters(t *testing.T) {
	cat := NewCatalog([]ModelEntry{
		{ID: "alpha", Provider: "p1", Label: "Exact Alpha", Tags: []string{"reasoning"}},
		{ID: "alpha-pro", Provider: "p1", Label: "Prefix Alpha"},
		{ID: "my-alpha-v2", Provider: "p2", Label: "Substring"},
		{ID: "a-l-x-p-h-a", Provider: "p2", Label: "Fuzzy"},
		{ID: "unrelated", Provider: "p2", Label: "Nope"},
	})

	got := cat.List(ModelFilter{Query: "alpha", Badge: "custom"})
	wantOrder := []string{"alpha", "alpha-pro", "my-alpha-v2", "a-l-x-p-h-a"}
	if len(got) != len(wantOrder) {
		t.Fatalf("List(Query=alpha, Badge=custom) returned %d items (%+v), want %d", len(got), got, len(wantOrder))
	}
	for i, id := range wantOrder {
		if got[i].ID != id {
			t.Errorf("got[%d].ID = %q, want %q", i, got[i].ID, id)
		}
	}

	// Exact provider + badge filter.
	byBadge := cat.List(ModelFilter{Provider: "p1", Badge: "custom"})
	if len(byBadge) != 2 {
		t.Fatalf("List(p1, custom) returned %d items, want 2", len(byBadge))
	}

	// Tag match.
	byTag := cat.List(ModelFilter{Query: "reasoning"})
	if len(byTag) != 1 || byTag[0].ID != "alpha" {
		t.Fatalf("List(Query=reasoning) = %+v, want [alpha]", byTag)
	}
}

func TestCatalog_ConcurrentAccess(t *testing.T) {
	cat := NewCatalog([]ModelEntry{{ID: "base", Provider: "openai"}})
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				cat.MergeDiscovered("ollama", []ModelEntry{{ID: "m1"}})
			}
		}()
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				_ = cat.List(ModelFilter{Query: "m"})
				_, _ = cat.Lookup("ollama", "m1")
				_, _ = cat.Default()
			}
		}()
	}
	wg.Wait()
}
