package provider

import "testing"

// TestPresetProvidersIncludeNewProviders verifies the curated preset provider
// list gained the expanded set of gateways, each paired with the correct API-key
// environment variable (referenced by name only).
func TestPresetProvidersIncludeNewProviders(t *testing.T) {
	byName := make(map[string]string, len(PresetProviders))
	for _, p := range PresetProviders {
		byName[p.Name] = p.EnvVar
	}

	want := map[string]string{
		"deepseek":      "DEEPSEEK_API_KEY",
		"groq":          "GROQ_API_KEY",
		"xai":           "XAI_API_KEY",
		"cerebras":      "CEREBRAS_API_KEY",
		"mistral":       "MISTRAL_API_KEY",
		"moonshotai":    "MOONSHOT_API_KEY",
		"moonshotai-cn": "MOONSHOT_API_KEY",
		"kimi-coding":   "KIMI_API_KEY",
		"zai":           "ZAI_API_KEY",
		"zai-coding-cn": "ZAI_CODING_CN_API_KEY",
		"fireworks":     "FIREWORKS_API_KEY",
		"together":      "TOGETHER_API_KEY",
		"huggingface":   "HF_TOKEN",
		"minimax":       "MINIMAX_API_KEY",
		"minimax-cn":    "MINIMAX_CN_API_KEY",
		"xiaomi":        "XIAOMI_API_KEY",
	}
	for name, env := range want {
		got, ok := byName[name]
		if !ok {
			t.Errorf("PresetProviders missing provider %q", name)
			continue
		}
		if got != env {
			t.Errorf("provider %q env var = %q, want %q", name, got, env)
		}
	}

	// Every preset provider must be a known provider in the central registry, so
	// selecting a preset can always be resolved to a working Provider.
	for _, p := range PresetProviders {
		if p.Name == "ollama" {
			continue // local pseudo-provider, not in the registry
		}
		if _, ok := LookupProviderSpec(p.Name); !ok {
			t.Errorf("preset provider %q has no ProviderSpec in the registry", p.Name)
		}
	}
}

// TestPresetCatalogCountsPerProvider asserts each expanded provider contributes
// the expected number of curated entries.
func TestPresetCatalogCountsPerProvider(t *testing.T) {
	wantAtLeast := map[string]int{
		"deepseek":      2,
		"groq":          4,
		"xai":           3,
		"cerebras":      3,
		"mistral":       4,
		"moonshotai":    3,
		"moonshotai-cn": 2,
		"kimi-coding":   1,
		"zai":           4,
		"zai-coding-cn": 2,
		"fireworks":     4,
		"together":      4,
		"huggingface":   3,
		"minimax":       4,
		"minimax-cn":    2,
		"xiaomi":        3,
	}
	for provider, min := range wantAtLeast {
		got := PresetsByProvider(provider)
		if len(got) < min {
			t.Errorf("PresetsByProvider(%q) returned %d entries, want >= %d", provider, len(got), min)
		}
		for _, p := range got {
			if p.Provider != provider {
				t.Errorf("PresetsByProvider(%q) returned entry for %q", provider, p.Provider)
			}
			if p.ID == "" {
				t.Errorf("PresetsByProvider(%q) returned entry with empty ID", provider)
			}
		}
	}
}

// TestLookupPresetNewEntries verifies representative new model ids resolve to the
// correct owning provider and carry a non-empty label.
func TestLookupPresetNewEntries(t *testing.T) {
	cases := []struct {
		id       string
		provider string
	}{
		{"deepseek-flash", "deepseek"},
		{"deepseek-v4-pro", "deepseek"},
		{"llama-3.3-70b-versatile", "groq"},
		{"qwen/qwen3.8-27b", "groq"},
		{"grok-4.7", "xai"},
		{"grok-4.5", "xai"},
		{"qwen-3.8-27b", "cerebras"},
		{"mistral-large-latest", "mistral"},
		{"kimi-k3.1-pro", "moonshotai"},
		{"kimi-for-coding", "kimi-coding"},
		{"glm-5.4", "zai"},
		{"glm-5.3-flash", "zai"},
		{"claude-fable-5-2", "anthropic"},
		{"claude-sonnet-5-5", "anthropic"},
		{"gpt-6.3-astra", "openai"},
		{"gpt-6.2-sol", "openai"},
		{"gemini-4-neon", "google"},
		{"gemini-4-carbon", "google"},
		{"gemini-flash-latest", "google"},
		{"accounts/fireworks/models/gpt-oss-120b", "fireworks"},
		{"deepseek-ai/DeepSeek-V4.1-Flash-1017-spot", "together"},
		{"MiniMax-M4", "minimax"},
		{"mimo-v2.6-pro", "xiaomi"},
		{"qwen4-max", "dashscope"},
		{"hy4", "hunyuan"},
	}
	for _, tc := range cases {
		p, ok := LookupPreset(tc.id)
		if !ok {
			t.Errorf("LookupPreset(%q) not found", tc.id)
			continue
		}
		if p.Provider != tc.provider {
			t.Errorf("LookupPreset(%q).Provider = %q, want %q", tc.id, p.Provider, tc.provider)
		}
		if p.Label() == "" {
			t.Errorf("LookupPreset(%q).Label() is empty", tc.id)
		}
	}

	if _, ok := LookupPreset("this-model-does-not-exist"); ok {
		t.Error("LookupPreset returned ok for an unknown id")
	}
}
