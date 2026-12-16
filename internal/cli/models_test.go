package cli

import (
	"testing"

	"github.com/sparrow-agent/sparrow-agent/internal/cli/config"
)

func TestEffectiveEntryRoutingAndResolveConfiguredModel(t *testing.T) {
	noEnv := func(string) string { return "" }

	t.Run("built-in model ignores unrelated top-level gateway", func(t *testing.T) {
		res, err := ResolveConfiguredModel(
			config.ModelConfig{ID: "glm-5.4"},
			"https://top-gw.example/v1",
			"openai",
			noEnv,
		)
		if err != nil {
			t.Fatalf("ResolveConfiguredModel: %v", err)
		}
		if res.ProviderName != "zai" || res.ModelID != "glm-5.4" || res.BaseURL != "" || res.Protocol != "" {
			t.Fatalf("got %+v, want zai / glm-5.4 / empty overrides", res)
		}
	})

	t.Run("explicit provider ignores unrelated top-level protocol", func(t *testing.T) {
		res, err := ResolveConfiguredModel(
			config.ModelConfig{ID: "deepseek-flash", Provider: "deepseek"},
			"https://top-gw.example/v1",
			"openai",
			noEnv,
		)
		if err != nil {
			t.Fatalf("ResolveConfiguredModel: %v", err)
		}
		if res.ProviderName != "deepseek" || res.ModelID != "deepseek-flash" || res.BaseURL != "" {
			t.Fatalf("got %+v, want deepseek / deepseek-flash", res)
		}
	})

	t.Run("custom gateway id falls back to top-level base_url and protocol", func(t *testing.T) {
		res, err := ResolveConfiguredModel(
			config.ModelConfig{ID: "my-custom-id"},
			"https://top-gw.example/v1",
			"openai",
			noEnv,
		)
		if err != nil {
			t.Fatalf("ResolveConfiguredModel: %v", err)
		}
		if res.ProviderName != "openai" || res.ModelID != "my-custom-id" || res.BaseURL != "https://top-gw.example/v1" || res.Protocol != "openai" {
			t.Fatalf("got %+v, want openai gateway fallback", res)
		}
	})

	t.Run("entry base_url and protocol override top-level", func(t *testing.T) {
		res, err := ResolveConfiguredModel(
			config.ModelConfig{ID: "my-ant", BaseURL: "https://entry.example/v1", Protocol: "anthropic"},
			"https://top-gw.example/v1",
			"openai",
			noEnv,
		)
		if err != nil {
			t.Fatalf("ResolveConfiguredModel: %v", err)
		}
		if res.ProviderName != "anthropic" || res.ModelID != "my-ant" || res.BaseURL != "https://entry.example/v1" || res.Protocol != "anthropic" {
			t.Fatalf("got %+v, want anthropic entry override", res)
		}
	})
}
